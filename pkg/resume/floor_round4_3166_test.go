package resume

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// #3166 review round 4. A later release's refusal (floor.ErrNewer) never
// says to remove what it refuses, and nothing removes what that release
// wrote; only one a release before v0.58.0 wrote (floor.ErrBelow) gets the
// way on of removing it.

// laterMark4 is a later release's format floor.
const laterMark4 = "v0.59"

// home4 gives the test a HOME of its own, so the state directory holds only
// what it saves.
func home4(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir, err := GetStateDir()
	require.NoError(t, err)
	return dir
}

// asMark4 rewrites the JSON file at path as a release whose floor is mark
// wrote it, "" for v0.57.0, which wrote none, and returns what it wrote.
func asMark4(t *testing.T, path, mark string) string {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own file
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	require.Contains(t, fields, floor.Key, "what this build saves carries the floor")
	delete(fields, floor.Key)
	if mark != "" {
		fields[floor.Key] = json.RawMessage(`"` + mark + `"`)
	}
	data, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return string(data)
}

// read4 is the file at path, "" when there is none.
func read4(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own file
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(t, err)
	return string(data)
}

// saved4 saves a state of upload id, with a parent snapshot, and returns
// the two files.
func saved4(t *testing.T, dir, id string) (state, snap string) {
	t.Helper()
	require.NoError(t, SaveState(&UploadState{UploadID: id, StartTime: time.Now(), TotalFiles: 2, Bucket: "b",
		Prefix: "p", Settings: &UploadSettings{}}))
	require.NoError(t, SaveParentSnapshot(id, &ParentSnapshot{UploadID: "parent", Objects: map[string]string{"k": "e"}}))
	return filepath.Join(dir, id+StateFileExtension), filepath.Join(dir, id+ParentSnapshotExtension)
}

// TestMarkFoundCompleted_NamesAStateTheFloorRefusedByTheFloor pins #3166
// review round 4: a resume that found its upload complete, whose state the
// format floor refuses as it marks it completed, said to delete the state
// file and its parent snapshot, one a later release saved included, which
// that release reads. The error names it by the floor now, with the way on
// from it, and the state is as it was.
func TestMarkFoundCompleted_NamesAStateTheFloorRefusedByTheFloor(t *testing.T) {
	for _, mark := range []string{"", laterMark4} {
		t.Run(fmt.Sprintf("floor %q", mark), func(t *testing.T) {
			dir := home4(t)
			id := fmt.Sprintf("mark-floor-%x", time.Now().UnixNano())
			statePath, _ := saved4(t, dir, id)
			before := asMark4(t, statePath, mark)

			note, err := MarkFoundCompleted(id)
			require.Error(t, err)
			assert.Empty(t, note)
			assert.Contains(t, err.Error(), "the local resume state of upload "+id+" couldn't be marked completed: ")
			assert.NotContains(t, err.Error(), "delete ", "the floor's way on, not a deletion by hand")
			if mark == "" {
				assert.ErrorIs(t, err, floor.ErrBelow)
				assert.Contains(t, err.Error(), floor.Message+"; its file is "+statePath+", which `cargoship resume clean "+
					id+"` removes")
			} else {
				assert.ErrorIs(t, err, floor.ErrNewer)
				assert.Contains(t, err.Error(), "upgrade cargoship to read it; its file, "+statePath+", is kept as it is")
				assert.NotContains(t, err.Error(), "resume clean", "nothing says to remove a later release's state")
			}
			assert.Equal(t, before, read4(t, statePath), "the state is as it was")
		})
	}
}

// TestDeleteState_KeepsTheStateWithASnapshotAReadRefuses pins #3166 review
// round 5, that a state and the parent snapshot beside it are one, as the
// #3170 review, round 3, judges them: DeleteState removed the snapshot with
// the state, unread, whichever release saved it. Each is read first now,
// and when a read refuses either, both are kept, and the error names the
// snapshot with the way on. `cargoship resume clean <id>`, the way on from
// one a release before v0.58.0 saved, removes both (RemoveStateAsAsked);
// one a later release saved it keeps, with the state, saying to upgrade.
func TestDeleteState_KeepsTheStateWithASnapshotAReadRefuses(t *testing.T) {
	for _, mark := range []string{"", laterMark4} {
		t.Run(fmt.Sprintf("floor %q", mark), func(t *testing.T) {
			dir := home4(t)
			id := fmt.Sprintf("delete-floor-%x", time.Now().UnixNano())
			statePath, snapPath := saved4(t, dir, id)
			state, snap := read4(t, statePath), asMark4(t, snapPath, mark)

			err := DeleteStateNoting(id, NotesTo(io.Discard))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "kept the parent snapshot of upload "+id+", "+snapPath+", as it is, not removed")
			assert.Equal(t, state, read4(t, statePath), "the state is kept with it")
			assert.Equal(t, snap, read4(t, snapPath))

			err = RemoveStateAsAsked(id, io.Discard)
			if mark == "" {
				require.NoError(t, err)
				assert.NoFileExists(t, statePath)
				assert.NoFileExists(t, snapPath, "the snapshot goes with the state, as asked")
				return
			}
			require.ErrorIs(t, err, floor.ErrNewer)
			assert.NotContains(t, err.Error(), "resume clean", "nothing says to remove a later release's snapshot")
			assert.Equal(t, state, read4(t, statePath))
			assert.Equal(t, snap, read4(t, snapPath))
		})
	}
}

// TestCleanupOrphanedParentSnapshots_KeepsOneALaterReleaseSaved pins #3166
// review round 4: the sweep of the parent snapshots no state is left for
// removed each unread, one a later release saved included. It keeps that
// one now, and names it in its error by the floor; RemoveStates, which
// `resume clean` runs, returns that refusal, not a warning and a count of
// what it couldn't remove. #3170 review, round 3: one a release before
// v0.58.0 saved it keeps too, as every one a read refuses, and the way on
// from it is to remove the file.
func TestCleanupOrphanedParentSnapshots_KeepsOneALaterReleaseSaved(t *testing.T) {
	dir := home4(t)
	orphan := func(id, mark string) (string, string) {
		_, snapPath := saved4(t, dir, id)
		require.NoError(t, os.Remove(filepath.Join(dir, id+StateFileExtension)))
		data := asMark4(t, snapPath, mark)
		old := time.Now().Add(-48 * time.Hour)
		require.NoError(t, os.Chtimes(snapPath, old, old))
		return snapPath, data
	}
	newer, newerData := orphan("orphan-newer-3166", laterMark4)
	below, belowData := orphan("orphan-below-3166", "")

	var warn bytes.Buffer
	removed, err := RemoveStates(nil, 24*time.Hour, &warn)
	assert.Empty(t, removed)
	require.Error(t, err)
	assert.ErrorIs(t, err, floor.ErrNewer)
	assert.NotErrorIs(t, err, ErrNotRemoved, "a refusal, not a removal that failed")
	assert.Contains(t, err.Error(), "the parent snapshot of upload orphan-newer-3166: ")
	assert.Contains(t, err.Error(), "its file, "+newer+", is kept as it is; upgrade cargoship to read it")
	assert.Contains(t, err.Error(), "the parent snapshot of upload orphan-below-3166: "+floor.Message+
		"; remove the file: no resume state is left for it")
	assert.NotContains(t, err.Error(), "resume clean")
	assert.Empty(t, warn.String(), "no warning stands for the refusal")
	assert.Equal(t, newerData, read4(t, newer), "the later release's snapshot is kept")
	assert.Equal(t, belowData, read4(t, below), "and one a release before v0.58.0 saved")
}

// TestUploadLock_UnlockKeepsTheLockFile pins the lock #3166 review round 4
// drops for a later release's state: Unlock releases it, so another run
// takes it, and keeps its file, which Release removes.
func TestUploadLock_UnlockKeepsTheLockFile(t *testing.T) {
	dir := home4(t)
	const id = "unlock-3166"
	l, err := LockUpload(id)
	require.NoError(t, err)
	file := filepath.Join(dir, id+LockExtension)
	require.FileExists(t, file)

	require.NoError(t, l.Unlock())
	assert.FileExists(t, file, "Unlock keeps the lock file")
	require.NoError(t, l.Unlock(), "a second Unlock is no error")
	require.NoError(t, l.Release(), "nor a Release after it")
	assert.FileExists(t, file, "which removes nothing then")

	again, err := LockUpload(id)
	require.NoError(t, err, "the lock is released")
	require.NoError(t, again.Release())
	assert.NoFileExists(t, file)
}
