package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #3166 review round 4. Nothing removes or writes over what a later release
// wrote, and a floor refusal found at any point is a refusal: it is named,
// with the way on from it, and the command exits 1.

// snapshotFileOf is the parent snapshot file of upload id, beside its
// state, in the state directory of this test's HOME.
func snapshotFileOf(t *testing.T, id string) string {
	t.Helper()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	return filepath.Join(dir, id+resume.ParentSnapshotExtension)
}

// savedSnapshot saves a parent snapshot of upload id, as an incremental
// upload saves it, and returns its file.
func savedSnapshot(t *testing.T, id string) string {
	t.Helper()
	require.NoError(t, resume.SaveParentSnapshot(id, &resume.ParentSnapshot{UploadID: "parent",
		Objects: map[string]string{"k": "e"}}))
	return snapshotFileOf(t, id)
}

// TestResumeClean_KeepsAStateWhoseParentSnapshotALaterReleaseSaved pins
// #3166 review round 4: each form of `resume clean` that removed a state
// removed the parent snapshot beside it unread, one a later release saved
// included, which that release reads. Each keeps the state and the snapshot
// now, names the snapshot by the floor, with the way on from it, to
// upgrade, and fails, exit 1; and the upload's reservation isn't marked as
// one no resume can finish.
func TestResumeClean_KeepsAStateWhoseParentSnapshotALaterReleaseSaved(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(id string) []string
		done bool // the state is completed
	}{
		{"resume clean", func(string) []string { return []string{"clean"} }, false},
		{"resume clean --completed", func(string) []string { return []string{"clean", "--completed"} }, true},
		{"resume clean ID", func(id string) []string { return []string{"clean", id} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			emptyHome(t)
			store := cleanStore(t)
			id := cleanID()
			savedState(t, id, "", time.Now().Add(-48*time.Hour))
			if tc.done {
				completed3159(t)(id)
			}
			leftRun(t, store, id, "x")
			state := readFile3166(t, stateFileOf(t, id))
			snapPath := savedSnapshot(t, id)
			snap := string(asV059File(t, snapPath))
			reservations := len(reservationsOf(t, store, id))

			out, err := runResume3166(t, tc.args(id)...)
			require.Error(t, err, "%v beside a later release's snapshot:\n%s", tc.args(id), out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.ErrorIs(t, err, floor.ErrNewer)
			assert.Contains(t, err.Error(), "the parent snapshot of upload "+id+": ")
			assert.Contains(t, err.Error(), "upgrade cargoship to read it; its file, "+snapPath+", is kept as it is")
			assert.NotContains(t, err.Error(), "cargoship resume clean", "nothing says to remove it")

			assert.Equal(t, state, readFile3166(t, stateFileOf(t, id)), "the state is kept:\n%s", out)
			assert.Equal(t, snap, readFile3166(t, snapPath), "and the snapshot, as that release saved it")
			assert.Len(t, reservationsOf(t, store, id), reservations, "and the reservation")
			assert.False(t, markedOf(t, store, id), "which isn't marked as one no resume can finish:\n%s", out)
		})
	}
}

// TestResumeClean_KeepsAnOrphanedParentSnapshotALaterReleaseSaved pins
// #3166 review round 4: `resume clean` and `resume clean --completed`
// removed each parent snapshot no state is left for, a day old, unread, one
// a later release saved included. Each keeps that one now, names it by the
// floor, and fails; one a release before v0.58.0 saved it removes, as any
// other.
func TestResumeClean_KeepsAnOrphanedParentSnapshotALaterReleaseSaved(t *testing.T) {
	for _, args := range [][]string{{"clean"}, {"clean", "--completed"}} {
		t.Run("resume "+args[len(args)-1], func(t *testing.T) {
			emptyHome(t)
			orphan := func(mark string) (string, string) {
				id := cleanID()
				savedState(t, id, "", time.Now())
				path := savedSnapshot(t, id)
				require.NoError(t, os.Remove(stateFileOf(t, id)))
				data := string(asFloorFile(t, path, mark))
				old := time.Now().Add(-48 * time.Hour)
				require.NoError(t, os.Chtimes(path, old, old))
				return path, data
			}
			newer, newerData := orphan(laterMark)
			below, _ := orphan("")

			out, err := runResume3166(t, args...)
			require.Error(t, err, "%v beside a later release's orphaned snapshot:\n%s", args, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.ErrorIs(t, err, floor.ErrNewer)
			assert.Contains(t, err.Error(), "upgrade cargoship to read it; its file, "+newer+", is kept as it is")
			assert.NotContains(t, err.Error(), "cargoship resume clean", "nothing says to remove it")
			assert.Equal(t, newerData, readFile3166(t, newer), "the later release's snapshot is kept:\n%s", out)
			assert.NoFileExists(t, below, "one a release before v0.58.0 saved is removed")
		})
	}
}

// TestResume_RefusesAParentSnapshotTheFloorRefusesBeforeItsFirstWrite pins
// #3166 review round 4: a resume whose upload's parent snapshot the format
// floor refused warned that it couldn't read it, and took and saved a new
// one over it, one a later release saved included; and it saved the state
// first, as it starts (keepResumedState). It refuses now, before that first
// write, naming the snapshot by the floor with the way on from it, and the
// state and the snapshot are as they were.
func TestResume_RefusesAParentSnapshotTheFloorRefusesBeforeItsFirstWrite(t *testing.T) {
	for _, mark := range []string{"", laterMark} {
		t.Run("floor "+mark, func(t *testing.T) {
			emptyHome(t)
			t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // nothing leaves the machine, whatever runs
			id := cleanID()
			savedState(t, id, "", time.Now())
			state := readFile3166(t, stateFileOf(t, id))
			snapPath := savedSnapshot(t, id)
			snap := string(asFloorFile(t, snapPath, mark))

			out, err := runResume3166(t, id)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "can't resume upload "+id+": the parent snapshot of upload "+id+": ")
			if mark == "" {
				assert.ErrorIs(t, err, floor.ErrBelow)
				assert.Contains(t, err.Error(), floor.Message+"; its file is "+snapPath+", which `cargoship resume clean "+
					id+"` removes, with the upload's state")
			} else {
				assert.ErrorIs(t, err, floor.ErrNewer)
				assert.Contains(t, err.Error(), "upgrade cargoship to read it; its file, "+snapPath+", is kept as it is")
				assert.NotContains(t, err.Error(), "cargoship resume clean", "nothing says to remove it")
			}
			assert.NotContains(t, out, "can't be read", "a refusal, not a warning")
			assert.Equal(t, state, readFile3166(t, stateFileOf(t, id)), "the state isn't saved again")
			assert.Equal(t, snap, readFile3166(t, snapPath), "nor the snapshot")
		})
	}
}

// TestResumedParent_RefusesASnapshotTheFloorRefuses pins the same refusal
// where the resume reads the snapshot for its check (resumedParent), as
// when a run of a later release saved it after keepResumedState looked: it
// was a warning, and the check took a new snapshot and saved it over it.
func TestResumedParent_RefusesASnapshotTheFloorRefuses(t *testing.T) {
	emptyHome(t)
	id := cleanID()
	state := &resume.UploadState{UploadID: id, StartTime: time.Now(), Bucket: "b", Prefix: "p/",
		Settings: &resume.UploadSettings{PreviousUploadID: "parent", TransferMode: resume.TransferModeChunked}}
	require.NoError(t, resume.SaveState(state))
	snapPath := savedSnapshot(t, id)
	snap := string(asV059File(t, snapPath))

	var warn bytes.Buffer
	p, err := resumedParent(context.Background(), &warn, deniedS3("InternalError"), nil, state, nil)
	require.Error(t, err, warn.String())
	assert.Nil(t, p)
	assert.ErrorIs(t, err, floor.ErrNewer)
	assert.Contains(t, err.Error(), "upgrade cargoship to read it; its file, "+snapPath+", is kept as it is")
	assert.Empty(t, warn.String(), "a refusal, not a warning")
	assert.Equal(t, snap, readFile3166(t, snapPath), "the snapshot is as that release saved it")
}

// TestSweepOrphanedSnapshots_KeepsOneALaterReleaseSaved pins #3166 review
// round 4 for a ghostship agent, which sweeps the parent snapshots no state
// is left for each cycle: it removed one a later release saved unread. It
// keeps it now, and logs it by the floor, with its file and the way on, to
// upgrade; the agent passes over it, as over a state the floor refuses.
func TestSweepOrphanedSnapshots_KeepsOneALaterReleaseSaved(t *testing.T) {
	emptyHome(t)
	id := cleanID()
	savedState(t, id, "", time.Now())
	path := savedSnapshot(t, id)
	require.NoError(t, os.Remove(stateFileOf(t, id)))
	data := string(asV059File(t, path))
	old := time.Now().Add(-2 * orphanSnapshotAge)
	require.NoError(t, os.Chtimes(path, old, old))

	// The record's fields, decoded, as a text handler escapes the
	// backslashes of a Windows path.
	var log bytes.Buffer
	sweepOrphanedSnapshots(slog.New(slog.NewJSONHandler(&log, nil)))
	var rec map[string]any
	require.NoError(t, json.Unmarshal(log.Bytes(), &rec), log.String())
	assert.Equal(t, "the format floor refused a parent snapshot no resume state is left for, so it is kept", rec["msg"])
	logged, _ := rec["err"].(string)
	assert.Contains(t, logged, "upgrade cargoship to read it; its file, "+path+", is kept as it is")
	assert.NotContains(t, log.String(), "couldn't remove")
	assert.Equal(t, data, readFile3166(t, path), "the snapshot is kept")
}
