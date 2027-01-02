package cmd

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestUnreadableManifestRefusals_NameNoFullVersion pins #1849's first item
// for both refusals, a ghostship cycle's and sync's: manifests under the
// prefix that can't be read, a damaged one alone or beside one S3 denies,
// name the way past them, and no full version, which doesn't get past them.
// Any other read failure still names one.
func TestUnreadableManifestRefusals_NameNoFullVersion(t *testing.T) {
	unreadable := func(errs ...error) error {
		u := &manifest.UnreadableManifestsError{Bucket: "fleet-bucket", ListPrefix: "writers/w1/uploads/"}
		for i, err := range errs {
			u.Manifests = append(u.Manifests, manifest.UnreadableManifest{UploadID: fmt.Sprintf("v%d", i+1), Err: err})
		}
		return fmt.Errorf("failed to find latest manifest: %w", u)
	}
	damaged := errors.New("manifest s3://fleet-bucket/writers/w1/uploads/v1/manifest.json.gz exists but could not be parsed")
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	way := "A full version doesn't get past this: every %s lists the manifests under s3://fleet-bucket/writers/w1/uploads/ " +
		"and is refused while one can't be read, since it may be the newest version. Make each one readable: fix what " +
		"refuses the read, as the error above says, or put back a readable copy of a damaged one, such as an earlier " +
		"object version if the bucket keeps them. A manifest that can't be repaired can be removed by hand, which gives " +
		"up its version; `cargoship delete s3://fleet-bucket/writers/w1/uploads/<upload-id>` then removes the rest of " +
		"that upload's objects, found by listing them"
	for _, c := range []struct {
		name     string
		err      error
		fullWay  bool
		cycleWay string
	}{
		{"a damaged manifest", unreadable(damaged), false, "cycle of this writer"},
		{"a damaged one beside a denied one", unreadable(denied, damaged), false, "cycle of this writer"},
		{"another read failure", errors.New("cargoship-test-1849: SlowDown"), true, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			store, err := manifestcache.NewStore(t.TempDir())
			require.NoError(t, err)
			p := watchPathParams(t, store)
			p.bucket, p.prefix = "fleet-bucket", "writers/w1"
			got := resolvePreviousManifest(p, s3Fails(c.err))
			require.Error(t, got.err)
			msg := got.err.Error()
			synced := previousManifestReadError("fleet-bucket", "writers/w1", c.err).Error()
			if c.fullWay {
				assert.Contains(t, msg, "Fix the cause, or run "+forceSyncCommand(p))
				assert.Contains(t, synced, "rerun with --force")
				return
			}
			assert.NotContains(t, msg, "sync --force")
			assert.Contains(t, msg, fmt.Sprintf(way, c.cycleWay))
			assert.NotContains(t, synced, "--force")
			assert.Contains(t, synced, fmt.Sprintf(way, "sync to this prefix"))
		})
	}
}

// TestUnreadableManifestsWay_SaysWhatARemovalGivesUp pins #1849's review
// round 2. A removal gives up every later version that builds on the
// manifest removed (I1), so the way names them, the refusal on their chain
// the next run gets, and the order delete takes. A manifest a newer
// cargoship wrote isn't damaged, so its way is that cargoship, not its
// removal. Round 3: while another manifest can't be read, the versions a
// removal may also give up are named (I1, the reviewer's two probes), the
// newer cargoship is to be run first, the versions given up are deleted in
// the order named (N1), and objects another upload uses stay (N2).
func TestUnreadableManifestsWay_SaysWhatARemovalGivesUp(t *testing.T) {
	damaged := errors.New("manifest exists but could not be parsed: gzip: invalid header")
	// #3166 review round 10, rule G: as the manifest's reader refuses it,
	// a later release's refusal (floor.Later).
	newer := floor.Later(fmt.Errorf("%w: its manifest requires the format feature(s) \"future\"",
		manifest.ErrNeedsNewerCargoship))
	many := make([]string, manifest.MaxNamedSkipped+2)
	for i := range many {
		many[i] = fmt.Sprintf("d%02d", i)
	}
	// #3166 review round 9: upgrade1's way on, to upgrade, is the listing's.
	const (
		lead     = "A full version doesn't get past this: every sync to this prefix lists the manifests under s3://b/p/uploads/ and is refused while one can't be read, since it may be the newest version."
		repair   = " Make each one readable: fix what refuses the read, as the error above says, or put back a readable copy of a damaged one, such as an earlier object version if the bucket keeps them. A manifest that can't be repaired can be removed by hand, which gives up its version"
		alone    = "; `cargoship delete s3://b/p/uploads/<upload-id>` then removes the rest of that upload's objects, found by listing them"
		later    = " and every later version that builds on it, since none of them restores without it: "
		chain    = ". The next sync to this prefix is then refused on the broken chain of those versions, and names a full version, which clears it. `cargoship delete s3://b/p/uploads/<upload-id>` removes the rest of an upload's objects, found by listing them, and refuses one that a later version builds on: delete the versions given up first, in the order named, or pass --allow-dependents, which makes each upload its refusal names unrestorable"
		upgrade1 = " A newer cargoship wrote the manifest of upload n1. It isn't damaged, so don't remove it."
		first    = " Remove the damaged manifest here only after upgrading: the upgraded cargoship reads the whole chain, so its refusal names every version the removal gives up."
		// Round 4 (N4): beside two damaged ones, it can't name every one.
		firstOf2 = " Remove a damaged manifest here only after upgrading: the upgraded cargoship reads the rest of the chain, so its refusal names more of the versions the removal gives up, and, while another damaged manifest can't be read, those it may also give up."
		unknown  = ". While another manifest here can't be read, whether it, or a version whose chain runs through it, builds on the one removed is unknown, so the removal may also give those up: "
		refused  = ". Delete refuses on the same grounds; pass --allow-unreadable only once you know none of them builds on the upload"
		keep     = ". If delete names other uploads that use the upload's objects (a compacted version or a copy that names them, or an interrupted upload), leave those objects in place rather than pass --allow-dependents"
	)
	others := strings.Replace(repair, "each one", "each of the others", 1)
	for _, c := range []struct {
		name string
		ms   []manifest.UnreadableManifest
		want string
	}{
		{"a damaged manifest no version builds on", []manifest.UnreadableManifest{{UploadID: "v1", Err: damaged}},
			lead + repair + alone + keep},
		{"a damaged manifest later versions build on",
			[]manifest.UnreadableManifest{{UploadID: "v1", Err: damaged, Dependents: []string{"v3", "v2"}}},
			lead + repair + later + "removing upload v1's gives up uploads v3, v2" + chain + keep},
		{"two damaged manifests, one built on",
			[]manifest.UnreadableManifest{{UploadID: "v1", Err: damaged, Dependents: []string{"v2"}},
				{UploadID: "w1", Err: damaged, MaybeDependents: []string{"v2"}}},
			lead + repair + later + "removing upload v1's gives up upload v2" + chain + unknown +
				"removing upload v1's may also give up upload w1; removing upload w1's may also give up uploads v1, v2" +
				refused + keep},
		{"a manifest many versions build on",
			[]manifest.UnreadableManifest{{UploadID: "v1", Err: damaged, Dependents: many}},
			lead + repair + later + "removing upload v1's gives up uploads " + strings.Join(many[:manifest.MaxNamedSkipped], ", ") +
				" and 2 more" + chain + keep},
		// Probe 1: v1 is damaged, a newer cargoship wrote v2 on v1, and v3
		// builds on v2. Removing v1 gives up v2 and v3, which went unnamed.
		{"the reviewer's probe 1: a damaged manifest, and a newer cargoship's that builds on it",
			[]manifest.UnreadableManifest{{UploadID: "v1", Err: damaged, MaybeDependents: []string{"v3"}},
				{UploadID: "v2", Err: newer, Dependents: []string{"v3"}}},
			lead + strings.ReplaceAll(upgrade1, "n1", "v2") + first + others + alone + unknown +
				"removing upload v1's may also give up uploads v2, v3" + refused + keep},
		// Probe 2: v1 and v2 are damaged, and v3 builds on v2. Only v2's
		// dependent was named; removing v1 may give up v2 and v3.
		{"the reviewer's probe 2: two damaged manifests in one chain",
			[]manifest.UnreadableManifest{{UploadID: "v1", Err: damaged, MaybeDependents: []string{"v3"}},
				{UploadID: "v2", Err: damaged, Dependents: []string{"v3"}}},
			lead + repair + later + "removing upload v2's gives up upload v3" + chain + unknown +
				"removing upload v1's may also give up uploads v2, v3; removing upload v2's may also give up upload v1" +
				refused + keep},
		{"a manifest a newer cargoship wrote", []manifest.UnreadableManifest{{UploadID: "n1", Err: newer, Dependents: []string{"n2"}}},
			strings.TrimSuffix(lead+upgrade1, ".")},
		{"two manifests a newer cargoship wrote",
			[]manifest.UnreadableManifest{{UploadID: "n1", Err: newer}, {UploadID: "n2", Err: newer}},
			lead + " A newer cargoship wrote the manifests of uploads n1, n2. They aren't damaged, so don't remove them"},
		{"one a newer cargoship wrote beside a damaged one",
			[]manifest.UnreadableManifest{{UploadID: "n1", Err: newer}, {UploadID: "v1", Err: damaged}},
			lead + upgrade1 + first + others + alone + unknown + "removing upload v1's may also give up upload n1" + refused + keep},
		{"one a newer cargoship wrote beside two damaged ones",
			[]manifest.UnreadableManifest{{UploadID: "n1", Err: newer}, {UploadID: "v1", Err: damaged}, {UploadID: "w1", Err: damaged}},
			lead + upgrade1 + firstOf2 + others + alone + unknown + "removing upload v1's may also give up uploads n1, w1; " +
				"removing upload w1's may also give up uploads n1, v1" + refused + keep},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := &manifest.UnreadableManifestsError{Bucket: "b", ListPrefix: "p/uploads/", Manifests: c.ms}
			assert.Equal(t, c.want, unreadableManifestsWay(u, "sync to this prefix"))
		})
	}

	// More than five manifests later versions build on: the first five, then
	// a count.
	var ms []manifest.UnreadableManifest
	for i := range 7 {
		ms = append(ms, manifest.UnreadableManifest{UploadID: fmt.Sprintf("v%d", i), Err: damaged, Dependents: []string{"later"}})
	}
	got := unreadableManifestsWay(&manifest.UnreadableManifestsError{Bucket: "b", ListPrefix: "p/uploads/", Manifests: ms},
		"cycle of this writer")
	assert.Contains(t, got, "removing upload v4's gives up upload later; and 2 more. The next cycle of this writer then finds "+
		"the version those build on gone, and uploads a full version, with a warning that names their broken chain.")
	assert.NotContains(t, got, "v5's gives up")
	// And of what each may also give up.
	assert.Contains(t, got, "removing upload v0's may also give up uploads v1, v2, v3, v4, v5, v6; ")
	assert.Contains(t, got, "removing upload v4's may also give up uploads v0, v1, v2, v3, v5, v6; and 2 more. Delete refuses")
	assert.NotContains(t, got, "v5's may also")
}
