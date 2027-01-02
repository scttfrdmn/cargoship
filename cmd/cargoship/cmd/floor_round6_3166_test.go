package cmd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/restore"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #3166 review round 6, rule D: floor.ErrBelow's text is the fact alone,
// "written by a release before v0.58.0", and each kind's refusal adds the
// way on that works for that kind, once. The text gave a manifest's, to
// restore the data and upload it again, for every kind, beside the kind's
// own.

// manifestWayOn is the manifest's way on, which no other kind's refusal
// gives.
const manifestWayOn = "upload it again"

// assertOneWayOn asserts that msg, a refusal of what a release before
// v0.58.0 wrote, gives way, the way on from its kind, once
// (floortest.AssertEachWayOnOnce, #3166 review round 8), and no manifest's.
func assertOneWayOn(t *testing.T, msg, way string) {
	t.Helper()
	assert.Contains(t, msg, floor.Message+"; "+way, "the fact, then the way on from it")
	floortest.AssertEachWayOnOnce(t, msg, way)
	assert.NotContains(t, msg, manifestWayOn, "a manifest's way on: %s", msg)
	assert.NotContains(t, msg, "restore it with that release", "a manifest's way on: %s", msg)
}

// TestFloorRefusals_EachKindGivesItsOwnWayOnOnce pins rule D for each kind
// but a manifest, through the command, or the step of it, that refuses it.
func TestFloorRefusals_EachKindGivesItsOwnWayOnOnce(t *testing.T) {
	t.Run("a resume state, resume ID", func(t *testing.T) {
		const id = "20261231-3166eeee00000001"
		stateHome3166(t)
		path := saveV057State(t, id)
		_, err := runResume3166(t, id)
		require.ErrorIs(t, err, floor.ErrBelow)
		assertOneWayOn(t, err.Error(), "its file is "+path+", which `cargoship resume clean "+id+"` removes")
	})
	t.Run("a resume state, resume list", func(t *testing.T) {
		const id = "20261231-3166eeee00000002"
		stateHome3166(t)
		path := saveV057State(t, id)
		_, err := runResume3166(t, "list")
		require.ErrorIs(t, err, floor.ErrBelow)
		assertOneWayOn(t, err.Error(), "its file is "+path+", which `cargoship resume clean "+id+"` removes")
	})
	t.Run("a parent snapshot, a resume's first write", func(t *testing.T) {
		emptyHome(t)
		id := cleanID()
		state := &resume.UploadState{UploadID: id, StartTime: time.Now(), Bucket: "b", Prefix: "p/",
			Settings: &resume.UploadSettings{}}
		require.NoError(t, resume.SaveState(state))
		path := savedSnapshot(t, id)
		asV057File(t, path)
		err := keepResumedState(io.Discard, state)
		require.ErrorIs(t, err, floor.ErrBelow)
		assertOneWayOn(t, err.Error(), "its file is "+path+", which `cargoship resume clean "+id+
			"` removes, with the upload's state")
	})
	t.Run("a restore job, restore jobs list", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		store, err := restore.NewDefaultStore()
		require.NoError(t, err)
		old, err := store.NewJob("s3://b/p/uploads/old", t.TempDir(), "us-east-1", "Standard", 7, "b", nil,
			restore.SelectionCriteria{}, 0, func(j *restore.Job) { j.UploadID = "old" })
		require.NoError(t, err)
		asV057File(t, filepath.Join(os.Getenv("XDG_DATA_HOME"), "cargoship", "restore-jobs", old.ID+".json"))
		cmd := newRestoreJobsListCmd()
		var runErr error
		captureStdout(t, func() { runErr = cmd.RunE(cmd, nil) })
		require.Error(t, runErr) // the files, each on a line of its own (restore.UnreadableJobsError.On)
		assertOneWayOn(t, runErr.Error(), "finish its restore with that release's signed binary (still downloadable), "+
			"or remove the file")
	})
	t.Run("a manifest cache record, a sync cycle", func(t *testing.T) {
		store, err := manifestcache.NewStore(t.TempDir())
		require.NoError(t, err)
		p := syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: "/data", writerID: "w1", manifestCache: store}
		k := cacheKeyFor(p)
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20261231-3166eeee00000003", Bucket: "b",
			Prefix: "writers/w1"}
		sent := manifest.ObjectStamp{Key: manifest.UploadKey("writers/w1", m.UploadID, manifest.ManifestFileNameGZ), Size: 1}
		require.NoError(t, store.SavePending(k, manifestcache.Pending{Sent: sent}, m))
		asV057File(t, store.PendingPath(k))
		err = refusedCacheRecords(p)
		require.ErrorIs(t, err, floor.ErrBelow)
		msg := err.Error()
		assert.Contains(t, msg, store.PendingPath(k)+": "+floor.Message+". To go on with this release, move each "+
			"file named here out of the manifest cache directory")
		assert.Equal(t, 1, strings.Count(msg, "To go on with this release"), "the way on, once: %s", msg)
		assert.NotContains(t, msg, manifestWayOn)
		assert.NotContains(t, msg, "restore it with that release")
	})
	t.Run("a heartbeat, delete's live-writer check", func(t *testing.T) {
		got := liveWriterWarning(context.Background(), io.Discard, heartbeat3054{[]byte(`{"writer_id":"w1"}`)}, "b",
			"base/writers/w1", "u", time.Now())
		assertOneWayOn(t, got, fleet.HeartbeatWayOn)
	})
	t.Run("a heartbeat, fleet status's read", func(t *testing.T) {
		_, _, err := fleet.ReadWriterStatus(context.Background(), heartbeat3054{[]byte(`{"writer_id":"w1"}`)}, "b",
			"base/writers/w1")
		require.ErrorIs(t, err, floor.ErrBelow)
		assertOneWayOn(t, err.Error(), fleet.HeartbeatWayOn)
	})
	t.Run("a config file, any command", func(t *testing.T) {
		v057Home(t, v057Config)
		_, err := runRoot(t, "budget", "list")
		require.ErrorIs(t, err, floor.ErrBelow)
		assertOneWayOn(t, err.Error(), "add the top-level line `"+config.FloorLine+"` to it")
	})
	t.Run("a config file, config --validate", func(t *testing.T) {
		v057Home(t, v057Config)
		_, err := runRootAll(t, "config", "--validate")
		require.ErrorIs(t, err, floor.ErrBelow)
		assertOneWayOn(t, err.Error(), "add the top-level line `"+config.FloorLine+"` to it")
	})
	fleetWay := "add the top-level line `format_floor: v0.58` to the config, sign it again with " +
		"`cargoship ghostship sign-config`, and publish it"
	t.Run("a fleet config, validate-config", func(t *testing.T) {
		// #3166 review round 7: a file's way on is to add the line to it
		// (TestFloorRefusals_AFleetConfigFileGetsTheWayOnForAFile).
		const fileWay = "add the top-level line `format_floor: v0.58` to it"
		box := filepath.Join(t.TempDir(), "box.yaml")
		require.NoError(t, os.WriteFile(box, []byte(v057Box), 0o600))
		_, err := runGhostship(t, "validate-config", box)
		require.ErrorIs(t, err, floor.ErrBelow)
		assert.Contains(t, err.Error(), "fleet config: "+floor.Message+" ("+box+"); "+fileWay)
		assertOneWayOn(t, strings.Replace(err.Error(), " ("+box+")", "", 1), fileWay)
	})
	t.Run("a fleet config, a pull", func(t *testing.T) {
		p := &configPuller{bucket: "my-bucket", controlPrefix: fleet.ControlPrefix("nas", "box-1"), writerID: "box-1",
			defaults: runDefaults{storageClass: "STANDARD", shardCount: 10, shardStrategy: "round-robin"}}
		_, err := p.plan([]byte(v057Box), fleet.ConfigSignature{})
		require.ErrorIs(t, err, floor.ErrBelow)
		assertOneWayOn(t, err.Error(), fleetWay)
	})
	t.Run("a baseline, an agent's", func(t *testing.T) {
		f := newBaselineFixture(t)
		f.save(t, 5, strings.TrimSuffix(baselineV5, config.FloorLine+"\n"), f.priv, "w1")
		_, _, _, err := f.p.baseline()
		require.ErrorIs(t, err, floor.ErrBelow)
		msg := err.Error()
		// #3166 review round 9: the way on through floor.WithWay.
		assert.Contains(t, msg, "fleet config: "+floor.Message+". Refusing the pulled config; to go on with this "+
			"release, remove "+f.path())
		floortest.AssertEachWayOnOnce(t, msg, "remove ")
		assert.NotContains(t, msg, "sign it again", "not a fleet config's, which its file is no copy of")
		assert.NotContains(t, msg, manifestWayOn)
	})
	t.Run("a baseline, validate-config --baseline", func(t *testing.T) {
		dir := t.TempDir()
		base, next := filepath.Join(dir, "deployed.yaml"), filepath.Join(dir, "next.yaml")
		require.NoError(t, os.WriteFile(base, []byte(v057Box), 0o600))
		require.NoError(t, os.WriteFile(next, []byte(floored(v057Box)), 0o600))
		_, err := runGhostship(t, "validate-config", next, "--baseline", base)
		require.ErrorIs(t, err, floor.ErrBelow)
		msg := err.Error()
		assert.Contains(t, msg, "baseline: fleet config: "+floor.Message+" ("+base+"); to compare "+next+" with it, add "+
			"the top-level line `format_floor: v0.58` to that local copy, "+base+", first") // round 9: floor.WithWay
		floortest.AssertEachWayOnOnce(t, msg, "add the top-level line")
		assert.NotContains(t, msg, "sign it again")
		assert.NotContains(t, msg, manifestWayOn)
	})
}

// TestFloorRefusals_AManifestGivesTheDataWayOnOnce pins the one kind
// whose way on is to restore the data with that release and upload it
// again: a manifest, as a command reads it.
func TestFloorRefusals_AManifestGivesTheDataWayOnOnce(t *testing.T) {
	_, err := manifest.FromJSON([]byte(`{"version":"2.3","upload_id":"u","required_features":[]}`))
	require.ErrorIs(t, err, floor.ErrBelow)
	assert.Equal(t, "manifest: "+floor.Message+"; restore it with that release's signed binary (still "+
		"downloadable), then upload it again", err.Error())
}
