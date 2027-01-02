package resume

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/keep"
)

// TestDeleteState_ASnapshotThatCantBeRemoved pins #1625's review: DeleteState
// failed when the parent snapshot beside the state couldn't be removed, though
// the state file was gone, so its callers warned that the state was kept. The
// snapshot's removal is now a warning. #3170 review, round 3: a directory
// there is a snapshot DeleteState can't read, so it keeps the state with it,
// and says so; `cargoship resume clean <id>` removes the state as asked
// (RemoveStateAsAsked), and the snapshot left behind is the warning.
func TestDeleteState_ASnapshotThatCantBeRemoved(t *testing.T) {
	const id = "20261205-snapshot-stuck"
	require.NoError(t, SaveState(&UploadState{UploadID: id, SourceDir: "/src", Bucket: "b", StartTime: time.Now(),
		Settings: &UploadSettings{}}))
	dir, err := GetStateDir()
	require.NoError(t, err)
	path, err := parentSnapshotPath(dir, id)
	require.NoError(t, err)
	// A directory with a file in it is a snapshot os.Remove can't remove.
	require.NoError(t, os.MkdirAll(filepath.Join(path, "x"), 0o700))
	t.Cleanup(func() { _ = os.RemoveAll(path) })

	err = DeleteStateNoting(id, NotesTo(io.Discard))
	require.ErrorIs(t, err, keep.ErrKept, "a snapshot it can't read keeps the state with it")
	assert.True(t, StateExists(id))

	assert.NoError(t, RemoveStateAsAsked(id, io.Discard), "the state is removed; the snapshot left behind is a warning")
	assert.False(t, StateExists(id))
}

// TestCleanupOldStates_RemovesOrphanedSnapshots pins #1625's review: a
// parent snapshot whose state is gone (an upload killed before its first
// save, or a snapshot that couldn't be removed with its state) was never
// removed. CleanupOldStates now removes one older than maxAge. A recent one
// may be a running upload's, which saves its state only once its first chunk
// is stored, and one with a state is that state's.
func TestCleanupOldStates_RemovesOrphanedSnapshots(t *testing.T) {
	dir, err := GetStateDir()
	require.NoError(t, err)
	snap := &ParentSnapshot{UploadID: "20261205-parent", Objects: map[string]string{"k": "e"}}
	old := time.Now().Add(-48 * time.Hour)

	const orphan, recent, owned = "20261205-orphan-old", "20261205-orphan-new", "20261205-owned"
	for _, id := range []string{orphan, recent, owned} {
		require.NoError(t, SaveParentSnapshot(id, snap))
		t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
	}
	require.NoError(t, SaveState(&UploadState{UploadID: owned, SourceDir: "/src", Bucket: "b", StartTime: time.Now(),
		Settings: &UploadSettings{}}))
	for _, id := range []string{orphan, owned} {
		path, err := parentSnapshotPath(dir, id)
		require.NoError(t, err)
		require.NoError(t, os.Chtimes(path, old, old))
	}

	_, err = CleanupOldStates(24*time.Hour, io.Discard)
	require.NoError(t, err)
	for id, want := range map[string]bool{orphan: false, recent: true, owned: true} {
		got, err := LoadParentSnapshot(id)
		require.NoError(t, err)
		assert.Equal(t, want, got != nil, "snapshot %s kept", id)
	}
}
