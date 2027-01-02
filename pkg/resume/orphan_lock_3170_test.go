package resume

import (
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// crashedLock leaves upload id's lock file as a run that crashed leaves
// it: the file, which no process holds.
func crashedLock(t *testing.T, id string) string {
	t.Helper()
	l, err := LockUpload(id)
	require.NoError(t, err)
	require.NoError(t, l.Unlock())
	path := lockFileOf(t, id)
	require.FileExists(t, path)
	t.Cleanup(func() { _ = os.Remove(path) })
	return path
}

// TestCleanupOrphanedLocks_RemovesALockFileNoStateIsLeftFor pins #3170
// review, round 7, finding 6: a run that crashed leaves the lock file of
// its upload's runs, and the state's removal, a retire's or one by hand,
// left it for good. A lock file no state is left for, which no process
// holds, is removed under its lock; one a run holds, a run's that is going,
// is kept, and so is one beside a state.
func TestCleanupOrphanedLocks_RemovesALockFileNoStateIsLeftFor(t *testing.T) {
	const crashed, running, beside = "20270102-3170a0c0000000001", "20270102-3170a0c0000000002",
		"20270102-3170a0c0000000003"
	orphan := crashedLock(t, crashed)

	held, err := LockUpload(running) // as a run of it holds it, before its first save
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Release() })

	kept := crashedLock(t, beside)
	require.NoError(t, SaveState(&UploadState{UploadID: beside, SourceDir: "/src", Bucket: "b", StartTime: time.Now(),
		Settings: &UploadSettings{}}))
	t.Cleanup(func() { _ = RemoveStateAsAsked(beside, io.Discard) })

	removed, err := CleanupOrphanedLocks()
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	assert.NoFileExists(t, orphan, "a crashed run's lock file, no state left for it")
	assert.FileExists(t, lockFileOf(t, running), "the lock a run holds")
	assert.FileExists(t, kept, "the lock file beside a state")

	_, err = LockUpload(running)
	var locked *UploadLockedError
	assert.ErrorAs(t, err, &locked, "the run still holds its lock")
	l, err := LockUpload(crashed)
	require.NoError(t, err, "the next run of the crashed upload takes a new lock")
	require.NoError(t, l.Release())
}
