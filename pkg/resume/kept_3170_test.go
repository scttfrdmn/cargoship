package resume

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// damage is a way a local record can come to be one a read refuses: each
// is kept, by every write over it and every removal of it but the one its
// user asks for (#3170 review, round 3).
type damage struct {
	name string
	do   func(t *testing.T, path string)
}

// damages are the reads a write or a removal keeps a record on: all but
// one that confirms there is none.
func damages() []damage {
	return []damage{
		{"incomplete", func(t *testing.T, path string) {
			rewriteJSON(t, path, func(m map[string]any) { delete(m, "settings") })
		}},
		{"not JSON", func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("{"), 0o600)) }},
		{"a release before v0.58.0's", func(t *testing.T, path string) {
			rewriteJSON(t, path, func(m map[string]any) { delete(m, "format_floor") })
		}},
		{"a later release's", func(t *testing.T, path string) {
			rewriteJSON(t, path, func(m map[string]any) { m["format_floor"] = "v0.99" })
		}},
		{"unreadable", func(t *testing.T, path string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("a mode that refuses its owner a read")
			}
			require.NoError(t, os.Chmod(path, 0o000))
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		}},
	}
}

// rewriteJSON rewrites the JSON object at path with edit.
func rewriteJSON(t *testing.T, path string, edit func(map[string]any)) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own record
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(data, &m))
	edit(m)
	data, err = json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// keptState saves a state and a parent snapshot of a new upload and
// returns its ID and their files.
func keptState(t *testing.T) (id, statePath, snapPath string) {
	t.Helper()
	id = fmt.Sprintf("kept-3170-%x", time.Now().UnixNano())
	require.NoError(t, SaveState(&UploadState{UploadID: id, StartTime: time.Now(), SourceDir: "/data", Bucket: "b",
		Prefix: "p", Settings: &UploadSettings{FileChecksums: true}}))
	require.NoError(t, SaveParentSnapshot(id, &ParentSnapshot{UploadID: "parent", Objects: map[string]string{"k": "e"}}))
	dir, err := GetStateDir()
	require.NoError(t, err)
	return id, filepath.Join(dir, id+StateFileExtension), filepath.Join(dir, id+ParentSnapshotExtension)
}

// unchanged fails t unless path holds before.
func unchanged(t *testing.T, path string, before []byte, msg string) {
	t.Helper()
	_ = os.Chmod(path, 0o600)       // the unreadable damage, so the check reads it
	after, err := os.ReadFile(path) // #nosec G304 -- the test's own record
	require.NoError(t, err, "%s: nothing removes it", msg)
	assert.Equal(t, before, after, "%s: nothing writes over it", msg)
}

// snapshotOf reads path, whatever its mode.
func snapshotOf(t *testing.T, path string) []byte {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	_ = os.Chmod(path, 0o600)
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own record
	require.NoError(t, err)
	require.NoError(t, os.Chmod(path, fi.Mode().Perm()))
	return data
}

// TestStateWrites_KeepAStateAReadRefuses pins #3170's review, round 3, for
// the resume state: each write over a state and each removal of one
// decided for itself which errors of a read of it meant "keep it", and
// some read it not at all. SaveState wrote over any state, and DeleteState
// and the removals that go through it (RemoveStates, the clean of old
// states) removed any. Each re-reads the state just before, and keeps it on
// any error of that read but one that confirms there is none, with the way
// on from it. `resume clean <id>`, the way on, removes it (RemoveStateAsAsked).
func TestStateWrites_KeepAStateAReadRefuses(t *testing.T) {
	for _, d := range damages() {
		for name, op := range map[string]func(id string) error{
			"SaveState": func(id string) error {
				return SaveState(&UploadState{UploadID: id, StartTime: time.Now(), SourceDir: "/data", Bucket: "b",
					Prefix: "p", Settings: &UploadSettings{}})
			},
			"DeleteStateNoting": func(id string) error { return DeleteStateNoting(id, NotesTo(io.Discard)) },
			"RemoveStates": func(id string) error {
				_, err := RemoveStates([]string{id}, time.Hour, &discard{})
				return err
			},
		} {
			t.Run(d.name+", "+name, func(t *testing.T) {
				id, statePath, snapPath := keptState(t)
				t.Cleanup(func() { _ = os.Chmod(statePath, 0o600); _ = RemoveStateAsAsked(id, io.Discard) })
				snap := snapshotOf(t, snapPath)
				d.do(t, statePath)
				before := snapshotOf(t, statePath)

				err := op(id)
				require.Error(t, err, "the state is kept, and its refusal is the error")
				unchanged(t, statePath, before, "the state")
				unchanged(t, snapPath, snap, "the snapshot beside it")
			})
		}
	}
}

// TestSnapshotWrites_KeepASnapshotAReadRefuses is the round-3 rule for the
// parent snapshot: SaveParentSnapshot wrote over any, DeleteParentSnapshot
// removed any, and CleanupOrphanedParentSnapshots kept only a later
// release's. A resume takes a snapshot it can't use anew (#3170 review,
// finding 2), and now keeps the one it can't read. Round 4: but an orphan,
// whose state is gone, CleanupOrphanedParentSnapshots removes when it is
// this release's own older form, or damaged
// (TestCleanupOrphanedParentSnapshots_RemovesADamagedOrphan). Round 6,
// finding 5: and so does DeleteParentSnapshotNoting, the removal once the run it
// was saved for is over
// (TestDeleteParentSnapshot_RemovesADamagedSnapshotOfARunThatIsOver).
func TestSnapshotWrites_KeepASnapshotAReadRefuses(t *testing.T) {
	snapDamages := []damage{
		{"incomplete", func(t *testing.T, path string) { rewriteJSON(t, path, func(m map[string]any) { delete(m, "objects") }) }},
	}
	for _, d := range damages() {
		if d.name != "incomplete" {
			snapDamages = append(snapDamages, d)
		}
	}
	for _, d := range snapDamages {
		for name, op := range map[string]func(t *testing.T, id, statePath string) error{
			"SaveParentSnapshot": func(_ *testing.T, id, _ string) error {
				return SaveParentSnapshot(id, &ParentSnapshot{UploadID: "other", Objects: map[string]string{"k": "f"}})
			},
			"DeleteParentSnapshotNoting": func(_ *testing.T, id, _ string) error {
				return DeleteParentSnapshotNoting(id, io.Discard)
			},
			"CleanupOrphanedParentSnapshots": func(t *testing.T, _, statePath string) error {
				require.NoError(t, os.Remove(statePath)) // an orphan
				_, _, err := CleanupOrphanedParentSnapshots(-time.Hour)
				return err
			},
		} {
			if name != "SaveParentSnapshot" && (d.name == "incomplete" || d.name == "not JSON") {
				continue // removed, its owner gone
			}
			t.Run(d.name+", "+name, func(t *testing.T) {
				id, statePath, snapPath := keptState(t)
				t.Cleanup(func() { _ = os.Chmod(snapPath, 0o600); _ = os.Remove(snapPath); _ = RemoveStateAsAsked(id, io.Discard) })
				d.do(t, snapPath)
				before := snapshotOf(t, snapPath)

				err := op(t, id, statePath)
				require.Error(t, err, "the snapshot is kept, and its refusal is the error")
				unchanged(t, snapPath, before, "the snapshot")
			})
		}
	}
}

// discard is an io.Writer that keeps nothing.
type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
