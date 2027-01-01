package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// #3166 review round 7, rule E: every floor refusal states, in its own
// text, the way on from each kind it names, for the command and the input
// at hand. It never refers to another message for it, and never drops it
// where refusals are joined, cut short, or mixed with a later release's.

// sixUnreadable3166 is what a listing of s3://b/p/uploads/ returns when
// five manifests there are damaged and a sixth, upload old, is one a
// release before v0.58.0 wrote: the listing names five.
func sixUnreadable3166() *manifest.UnreadableManifestsError {
	u := &manifest.UnreadableManifestsError{Bucket: "b", ListPrefix: "p/uploads/"}
	for i := 1; i <= 5; i++ {
		u.Manifests = append(u.Manifests, manifest.UnreadableManifest{UploadID: fmt.Sprintf("damaged%d", i),
			Err: errors.New("manifest JSON: unexpected end of JSON input")})
	}
	u.Manifests = append(u.Manifests, manifest.UnreadableManifest{UploadID: "old",
		Err: fmt.Errorf("download manifest s3://b/p/uploads/old/manifest.json.gz: %w", floor.ManifestRefusal("manifest"))})
	return u
}

// TestFloorRefusals_ASixthManifestKeepsItsWayOn pins item 1: the listing
// names five manifests, and the way on from the sixth, which a release
// before v0.58.0 wrote, was left out with it; sync's way said it was in
// "the error above". The listing counts it now with the way on from it,
// and sync's way, and a cycle's, give the step that the next sync, or
// cycle, needs besides. So does delete's summary, which names five too.
//
// #3166 review round 8, rule F: sync's way restated the way on from it,
// which the listing states, so it was given twice, and for two of them the
// listing gave it once more. Each is stated once now
// (floortest.AssertEachWayOnOnce): the listing states the way on, and
// sync's way only its own step.
func TestFloorRefusals_ASixthManifestKeepsItsWayOn(t *testing.T) {
	const step = "with that release's `cargoship delete`"
	sixth := "and 1 more; for the one a release before v0.58.0 wrote: " + floor.ManifestWayOn
	t.Run("the listing", func(t *testing.T) {
		msg := sixUnreadable3166().Error()
		assert.Contains(t, msg, sixth)
		floortest.AssertEachWayOnOnce(t, msg, floor.ManifestWayOn)
	})
	t.Run("sync's refusal", func(t *testing.T) {
		err := previousManifestReadError("b", "p", fmt.Errorf("failed to find latest manifest: failed to list "+
			"manifests: %w", sixUnreadable3166()))
		msg := err.Error()
		assert.Contains(t, msg, " A release before v0.58.0 wrote the manifest of upload old: before the next sync to "+
			"this prefix, also remove the upload "+step+".")
		assert.NotContains(t, msg, "as the error above says, with the way on", "the way on is stated, not referred to")
		floortest.AssertEachWayOnOnce(t, msg, floor.ManifestWayOn, step)
	})
	t.Run("a cycle's way", func(t *testing.T) {
		way := unreadableManifestsWay(sixUnreadable3166(), "cycle of this writer")
		assert.Contains(t, way, " A release before v0.58.0 wrote the manifest of upload old: before the next cycle of "+
			"this writer, also remove the upload "+step+".")
		assert.NotContains(t, way, "as the error above says, with the way on")
		assert.NotContains(t, way, floor.ManifestWayOn, "the listing's, which the cycle's refusal states")
	})
	t.Run("two of them", func(t *testing.T) {
		u := sixUnreadable3166()
		u.Manifests = append(u.Manifests, manifest.UnreadableManifest{UploadID: "older", Err: floor.ManifestRefusal("manifest")})
		way := unreadableManifestsWay(u, "sync to this prefix")
		assert.Contains(t, way, " A release before v0.58.0 wrote the manifests of uploads old, older: before the next "+
			"sync to this prefix, also remove each such upload "+step+".")
		assert.Contains(t, u.Error(), "and 2 more; for each one a release before v0.58.0 wrote: "+floor.ManifestWayOn)
		floortest.AssertEachWayOnOnce(t, u.Error()+" "+way, floor.ManifestWayOn, step)
	})
	t.Run("delete's summary", func(t *testing.T) {
		var u []unreadableManifest
		for _, m := range sixUnreadable3166().Manifests {
			u = append(u, unreadableManifest{UploadID: m.UploadID, Err: m.Err})
		}
		msg := unreadableSummaryFor(io.Discard, u)
		assert.Contains(t, msg, sixth)
		floortest.AssertEachWayOnOnce(t, msg, floor.ManifestWayOn)
	})
	t.Run("delete's summary, seven before v0.58.0", func(t *testing.T) {
		var u []unreadableManifest
		for i := 1; i <= 7; i++ {
			u = append(u, unreadableManifest{UploadID: fmt.Sprintf("old%d", i), Err: floor.ManifestRefusal("manifest")})
		}
		msg := unreadableSummaryFor(io.Discard, u)
		assert.Contains(t, msg, "old5 (manifest: "+floor.Message+"); and 2 more; for each one a release before "+
			"v0.58.0 wrote: "+floor.ManifestWayOn)
		floortest.AssertEachWayOnOnce(t, msg, floor.ManifestWayOn)
	})
}

// TestFloorRefusals_AFleetConfigFileGetsTheWayOnForAFile pins item 2: a
// fleet config file that validate-config checks, as a draft, or that
// sign-config is to sign, or that run --config runs, with no signature and
// no pull, was told to add the line, sign it again and publish it. Signing
// and publishing do nothing for that file: adding the line is the way on,
// and the command then reads it. The signed config an agent pulls keeps
// the whole way: add the line, sign again, publish.
func TestFloorRefusals_AFleetConfigFileGetsTheWayOnForAFile(t *testing.T) {
	const fileWay = "add the top-level line `format_floor: v0.58` to it"
	dir := t.TempDir()
	box := filepath.Join(dir, "box.yaml")
	require.NoError(t, os.WriteFile(box, []byte(v057Box), 0o600))
	assertFileWay := func(t *testing.T, err error) {
		t.Helper()
		require.ErrorIs(t, err, floor.ErrBelow)
		msg := err.Error()
		assert.Contains(t, msg, "fleet config: "+floor.Message+" ("+box+"); "+fileWay)
		assertOneWayOn(t, strings.Replace(msg, " ("+box+")", "", 1), fileWay)
		assert.NotContains(t, msg, "sign it again", "a pulled config's way on")
		assert.NotContains(t, msg, "publish", "a pulled config's way on")
	}
	t.Run("validate-config", func(t *testing.T) {
		_, err := runGhostship(t, "validate-config", box)
		assertFileWay(t, err)
	})
	t.Run("sign-config", func(t *testing.T) {
		_, err := runGhostship(t, "config-keygen", "--out", dir)
		require.NoError(t, err)
		_, err = runGhostship(t, "sign-config", box, "--key", filepath.Join(dir, "config-signing-private.pem"),
			"--config-url", "s3://my-bucket/nas")
		assertFileWay(t, err)
	})
	t.Run("run --config", func(t *testing.T) {
		unparseableConfigHome(t, "") // an endpoint nothing listens on: a run past the check can't reach AWS
		_, err := runGhostship(t, "run", "--config", box, "--once", "--ignore-budget")
		assertFileWay(t, err)
	})
	t.Run("a pull", func(t *testing.T) {
		p := &configPuller{bucket: "my-bucket", controlPrefix: fleet.ControlPrefix("nas", "box-1"), writerID: "box-1",
			defaults: runDefaults{storageClass: "STANDARD", shardCount: 10, shardStrategy: "round-robin"}}
		_, err := p.plan([]byte(v057Box), fleet.ConfigSignature{})
		require.ErrorIs(t, err, floor.ErrBelow)
		assertOneWayOn(t, err.Error(), "add the top-level line `format_floor: v0.58` to the config, sign it again "+
			"with `cargoship ghostship sign-config`, and publish it")
	})
}

// TestFloorRefusals_ACacheGivesEachRecordItsWayOn pins item 3: a cycle
// whose manifest cache held a record a release before v0.58.0 wrote beside
// one a later release wrote was refused with no way on for the first, as
// the refusal of the later one says to upgrade, and the way on from the
// first was given only when none was a later release's. And a refusal with
// no store to name the directory of gave none. Each group is named now,
// with its way on, once.
func TestFloorRefusals_ACacheGivesEachRecordItsWayOn(t *testing.T) {
	t.Run("a record before v0.58.0 beside a later release's", func(t *testing.T) {
		store, err := manifestcache.NewStore(t.TempDir())
		require.NoError(t, err)
		p := syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: "/data", writerID: "w1", manifestCache: store}
		k := cacheKeyFor(p)
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20261231-3166eeee00000007", Bucket: "b",
			Prefix: "writers/w1"}
		require.NoError(t, store.Save(k, m, "v0.58.0"))
		asFloorFile(t, store.EntryPath(k), laterMark)
		sent := manifest.ObjectStamp{Key: manifest.UploadKey("writers/w1", m.UploadID, manifest.ManifestFileNameGZ), Size: 1}
		require.NoError(t, store.SavePending(k, manifestcache.Pending{Sent: sent}, m))
		asV057File(t, store.PendingPath(k))

		err = refusedCacheRecords(p)
		require.ErrorIs(t, err, floor.ErrBelow)
		require.ErrorIs(t, err, floor.ErrNewer)
		msg := err.Error()
		assert.Contains(t, msg, store.EntryPath(k), "each record is named")
		assert.Contains(t, msg, store.PendingPath(k)+": "+floor.Message)
		// #3166 review round 8, item 4: the later release's record refuses
		// every cycle of this release, --force too, so the move and the
		// --force come after the upgrade, which its refusal states, once.
		// Round 10: and the step for the uploads that release stored,
		// before the --force, whose next cycle is refused while one is left.
		assert.Contains(t, msg, ". After upgrading, move the file named here as written by a release before v0.58.0, "+
			"which no later release reads either, out of the manifest cache directory, "+agentPath(store.Dir())+
			". If s3://"+p.bucket+"/"+p.prefix+" still holds uploads a release before v0.58.0 stored, remove each "+
			"with that release's `cargoship delete` too")
		assert.Contains(t, msg, "cargoship sync --force")
		floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", ". Then run `", "that release's `cargoship delete`")
		assert.Less(t, strings.Index(msg, "upgrade cargoship"), strings.Index(msg, "After upgrading, move"))
		assert.NotContains(t, msg, "To go on", "no way on this release can't complete")
		assert.NotContains(t, msg, manifestWayOn)
	})
	t.Run("no store", func(t *testing.T) {
		p := syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: "/data", writerID: "w1"}
		file := filepath.Join(t.TempDir(), "pending.json")
		err := cacheFloorRefusal(p, fmt.Errorf("manifestcache: pending %s: %w", file, floor.ErrBelow))
		require.ErrorIs(t, err, floor.ErrBelow)
		msg := err.Error()
		assert.Contains(t, msg, file+": "+floor.Message+". To go on with this release, move each file named here "+
			"out of the directory it is in. If s3://b/writers/w1 still holds uploads a release before v0.58.0 "+
			"stored, remove each with that release's `cargoship delete` too")
		assert.Contains(t, msg, "cargoship sync --force")
		floortest.AssertEachWayOnOnce(t, msg, ". Then run `", "that release's `cargoship delete`")
	})
}

// TestFloorRefusals_DeletesGuardDoesntSayToFixAccessForTheFloor pins
// #3166 review round 7, rule E, for delete's guard: with a manifest under
// the prefix that a release before v0.58.0 wrote, its refusal gave the way
// on from it, and then said to fix access and retry, which does nothing for
// it. It says so only of the manifests the floor didn't refuse.
func TestFloorRefusals_DeletesGuardDoesntSayToFixAccessForTheFloor(t *testing.T) {
	old := unreadableManifest{UploadID: "old", Err: floor.ManifestRefusal("manifest")}
	damaged := unreadableManifest{UploadID: "damaged", Err: errors.New("AccessDenied")}
	for _, tc := range []struct {
		name       string
		unreadable []unreadableManifest
		way        string
	}{
		{"the floor's alone", []unreadableManifest{old}, "); re-run with --allow-unreadable to delete it anyway"},
		{"beside another", []unreadableManifest{old, damaged}, "); for those a release before v0.58.0 or a later " +
			"release didn't write, fix access and retry, or re-run with --allow-unreadable to delete it anyway"},
		{"another alone", []unreadableManifest{damaged}, "); fix access and retry, or re-run with --allow-unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &deleteGuard{unreadable: tc.unreadable}
			err := g.refusal("u1", guardOverrides{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.way)
			if tc.unreadable[0].UploadID == "old" {
				assert.Contains(t, err.Error(), floor.Message+"; "+floor.ManifestWayOn)
				floortest.AssertEachWayOnOnce(t, err.Error(), floor.ManifestWayOn) // round 8, rule F
			}
		})
	}
}
