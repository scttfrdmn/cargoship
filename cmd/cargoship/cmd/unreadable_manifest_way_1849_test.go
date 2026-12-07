package cmd

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
				assert.Contains(t, msg, "Fix the cause, or run `docker compose exec ghostship cargoship sync --force ")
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
// removal.
func TestUnreadableManifestsWay_SaysWhatARemovalGivesUp(t *testing.T) {
	damaged := errors.New("manifest exists but could not be parsed: gzip: invalid header")
	newer := fmt.Errorf("%w: its manifest requires the format feature(s) \"future\"", manifest.ErrNeedsNewerCargoship)
	many := make([]string, manifest.MaxNamedSkipped+2)
	for i := range many {
		many[i] = fmt.Sprintf("d%02d", i)
	}
	const (
		lead     = "A full version doesn't get past this: every sync to this prefix lists the manifests under s3://b/p/uploads/ and is refused while one can't be read, since it may be the newest version."
		repair   = " Make each one readable: fix what refuses the read, as the error above says, or put back a readable copy of a damaged one, such as an earlier object version if the bucket keeps them. A manifest that can't be repaired can be removed by hand, which gives up its version"
		alone    = "; `cargoship delete s3://b/p/uploads/<upload-id>` then removes the rest of that upload's objects, found by listing them"
		later    = " and every later version that builds on it, since none of them restores without it: "
		chain    = ". The next sync to this prefix is then refused on the broken chain of those versions, and names a full version, which clears it. `cargoship delete s3://b/p/uploads/<upload-id>` removes the rest of an upload's objects, found by listing them, and refuses one that a later version builds on: delete the versions given up first, newest first, or pass --allow-dependents, which makes each upload its refusal names unrestorable"
		upgrade1 = " A newer cargoship wrote the manifest of upload n1, as the error above says: run that cargoship, or a later one, to read it. It isn't damaged, so don't remove it."
	)
	for _, c := range []struct {
		name string
		ms   []manifest.UnreadableManifest
		want string
	}{
		{"a damaged manifest no version builds on", []manifest.UnreadableManifest{{UploadID: "v1", Err: damaged}},
			lead + repair + alone},
		{"a damaged manifest later versions build on",
			[]manifest.UnreadableManifest{{UploadID: "v1", Err: damaged, Dependents: []string{"v2", "v3"}}},
			lead + repair + later + "removing upload v1's gives up uploads v2, v3" + chain},
		{"two damaged manifests, one built on",
			[]manifest.UnreadableManifest{{UploadID: "v1", Err: damaged, Dependents: []string{"v2"}}, {UploadID: "w1", Err: damaged}},
			lead + repair + later + "removing upload v1's gives up upload v2" + chain},
		{"a manifest many versions build on",
			[]manifest.UnreadableManifest{{UploadID: "v1", Err: damaged, Dependents: many}},
			lead + repair + later + "removing upload v1's gives up uploads " + strings.Join(many[:manifest.MaxNamedSkipped], ", ") +
				" and 2 more" + chain},
		{"a manifest a newer cargoship wrote", []manifest.UnreadableManifest{{UploadID: "n1", Err: newer, Dependents: []string{"n2"}}},
			strings.TrimSuffix(lead+upgrade1, ".")},
		{"two manifests a newer cargoship wrote",
			[]manifest.UnreadableManifest{{UploadID: "n1", Err: newer}, {UploadID: "n2", Err: newer}},
			lead + " A newer cargoship wrote the manifests of uploads n1, n2, as the error above says: run that cargoship, " +
				"or a later one, to read them. They aren't damaged, so don't remove them"},
		{"one a newer cargoship wrote beside a damaged one",
			[]manifest.UnreadableManifest{{UploadID: "n1", Err: newer}, {UploadID: "v1", Err: damaged}},
			lead + upgrade1 + strings.Replace(repair, "each one", "each of the others", 1) + alone},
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
	assert.Contains(t, got, "removing upload v4's gives up upload later; and 2 more. The next cycle of this writer is then refused")
	assert.NotContains(t, got, "v5")
}
