package manifestcache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/keep"
)

// TestLastScanWritten pins what marks a key's record as written here (#1928
// review rounds 2 and 3): its lock file, marked once a record is saved.
// UpdateLastScan creates the lock before it saves (O_CREATE, and on Windows
// OPEN_ALWAYS), so the lock alone, as a crash or a full disk between the two
// leaves, marked the record written, and a key with no record then read as
// an operator's reset, checked for an empty source only. Only a saved record
// marks it now, and Delete unmarks it before it removes anything.
func TestLastScanWritten(t *testing.T) {
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	record := LastScan{Files: 4, At: at, Anchor: 4, AnchorAt: at}
	newKey := func(t *testing.T) (*Store, Key) {
		t.Helper()
		s, err := NewStore(t.TempDir())
		require.NoError(t, err)
		return s, Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	}

	t.Run("never written", func(t *testing.T) {
		s, k := newKey(t)
		assert.False(t, s.LastScanWritten(k))
	})

	t.Run("an update that writes nothing leaves the lock alone", func(t *testing.T) {
		s, k := newKey(t)
		require.NoError(t, s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) { return LastScan{}, false }))
		require.FileExists(t, s.lastScanLockPath(k), "the lock is created")
		assert.False(t, s.LastScanWritten(k), "but no record was written")
	})

	t.Run("a record that can't be saved", func(t *testing.T) {
		s, k := newKey(t)
		// A directory, not empty, at the record's name: the rename into place
		// fails, as a full disk fails the save.
		require.NoError(t, os.MkdirAll(filepath.Join(s.LastScanPath(k), "in-the-way"), 0o700))
		err := s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) { return record, true })
		require.Error(t, err)
		require.FileExists(t, s.lastScanLockPath(k))
		assert.False(t, s.LastScanWritten(k), "the lock alone doesn't mark it written")
	})

	t.Run("written, then reset", func(t *testing.T) {
		s, k := newKey(t)
		require.NoError(t, s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) { return record, true }))
		assert.True(t, s.LastScanWritten(k))
		require.NoError(t, os.Remove(s.LastScanPath(k)))
		assert.True(t, s.LastScanWritten(k), "a record removed beside its marked lock is a reset")
		require.NoError(t, s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) { return record, true }))
		assert.True(t, s.LastScanWritten(k), "and stays marked once written again")
	})

	t.Run("an empty lock", func(t *testing.T) {
		s, k := newKey(t)
		require.NoError(t, os.WriteFile(s.lastScanLockPath(k), nil, 0o600))
		assert.False(t, s.LastScanWritten(k), "as a crash between the lock and the save leaves")
	})

	t.Run("a lock that isn't a regular file", func(t *testing.T) {
		s, k := newKey(t)
		require.NoError(t, os.MkdirAll(filepath.Join(s.lastScanLockPath(k), "in-the-way"), 0o700))
		assert.False(t, s.LastScanWritten(k))
	})

	t.Run("deleted", func(t *testing.T) {
		s, k := newKey(t)
		require.NoError(t, s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) { return record, true }))
		require.True(t, s.LastScanWritten(k))
		require.NoError(t, s.Delete(k))
		assert.False(t, s.LastScanWritten(k))
		assert.NoFileExists(t, s.lastScanLockPath(k), "the lock is removed, last")
		assert.NoFileExists(t, s.LastScanPath(k))
	})

	// #1928 review round 4 (N2): through Delete itself, which stops at the
	// first file it can't remove. A non-empty directory in a file's place is
	// one. Delete unmarks the lock first, then removes the record, and the lock
	// last. #3170 review, round 3: a directory in a record's place is one a
	// read refuses, so Delete keeps every record, and unmarks nothing; the
	// entry's lock, which is no record, is removed after the records now.
	t.Run("a delete kept for a record a read refuses", func(t *testing.T) {
		s, k := newKey(t)
		require.NoError(t, s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) { return record, true }))
		require.True(t, s.LastScanWritten(k))
		require.NoError(t, os.MkdirAll(filepath.Join(s.RewritesPath(k), "in-the-way"), 0o700))

		require.ErrorIs(t, s.Delete(k), keep.ErrKept)
		assert.True(t, s.LastScanWritten(k), "nothing is unmarked")
		assert.FileExists(t, s.LastScanPath(k), "nor removed")
	})
	t.Run("a delete that stops after the record", func(t *testing.T) {
		s, k := newKey(t)
		require.NoError(t, s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) { return record, true }))
		require.True(t, s.LastScanWritten(k))
		stop := s.entryLockPath(k)
		require.NoError(t, os.RemoveAll(stop))
		require.NoError(t, os.MkdirAll(filepath.Join(stop, "in-the-way"), 0o700))

		require.Error(t, s.Delete(k), "it stops at %s", stop)
		assert.NoFileExists(t, s.LastScanPath(k), "the record is removed")
		assert.False(t, s.LastScanWritten(k), "a lock left behind doesn't read as a reset")
		assert.FileExists(t, s.lastScanLockPath(k), "the lock goes last")
	})
}
