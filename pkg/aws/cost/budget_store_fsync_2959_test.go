package cost

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/fsync"
)

// TestAtomicWriteFile_FsyncsBeforeAndAfterTheRename pins #2959 for the
// local budget store: atomicWriteFile renamed its temp file into place with
// no fsync, so after a power loss the store could come back zero-length,
// refused as ErrBudgetStoreCorrupt, which blocks every gated run until it is
// repaired. It now syncs the temp file, written in full, before the rename,
// and the directory after it. A failed sync fails the write, and a temp file
// that wasn't synced is neither renamed into place nor left behind.
func TestAtomicWriteFile_FsyncsBeforeAndAfterTheRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "budgets.json")
	data := []byte(`{"version":1}`)
	var calls []string
	ops := fsync.Ops{
		File: func(f *os.File) error {
			calls = append(calls, "file")
			fi, err := f.Stat()
			require.NoError(t, err)
			assert.Equal(t, int64(len(data)), fi.Size(), "the temp file is synced after it is written")
			_, err = os.Stat(path)
			assert.ErrorIs(t, err, os.ErrNotExist, "the temp file is synced before the rename")
			return f.Sync()
		},
		Dir: func(d string) error {
			calls = append(calls, "dir "+d)
			got, err := os.ReadFile(path) //nolint:gosec // the test's own temp dir
			require.NoError(t, err, "the directory is synced after the rename")
			assert.Equal(t, data, got)
			return nil
		},
	}
	require.NoError(t, atomicWriteFileOps(ops, path, data))
	assert.Equal(t, []string{"file", "dir " + dir}, calls)

	boom := errors.New("injected fsync failure")
	other := filepath.Join(dir, "other.json")
	require.ErrorIs(t, atomicWriteFileOps(fsync.Ops{File: func(*os.File) error { return boom }}, other, data), boom)
	_, err := os.Stat(other)
	assert.ErrorIs(t, err, os.ErrNotExist, "a temp file that wasn't synced isn't renamed into place")
	leftovers, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "nor left behind")

	// #2960 review round 2: once the file is renamed into place, a directory
	// sync that fails doesn't fail the write.
	newer := []byte(`{"version":2}`)
	require.NoError(t, atomicWriteFileOps(fsync.Ops{Dir: func(string) error { return boom }}, path, newer))
	got, err := os.ReadFile(path) //nolint:gosec // the test's own temp dir
	require.NoError(t, err)
	assert.Equal(t, newer, got)
}

// TestAtomicWriteFile_AnUnsupportedFileSyncIsNoFailure pins #2960 review
// round 2 for the local budget store: on a filesystem that can't fsync a
// file at all, every budget store write failed, where v0.55.0's, with no
// sync, went ahead. Such an answer is success now, with the new content in
// place; an EIO still fails the write, leaves the old content, and removes
// the temp file.
func TestAtomicWriteFile_AnUnsupportedFileSyncIsNoFailure(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EINVAL, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS} {
		t.Run(errno.Error(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "budgets.json")
			require.NoError(t, os.WriteFile(path, []byte(`{"version":1}`), 0o600))
			data := []byte(`{"version":2}`)
			require.NoError(t, atomicWriteFileOps(fsync.Ops{File: func(*os.File) error { return errno }}, path, data))
			got, err := os.ReadFile(path) //nolint:gosec // the test's own temp dir
			require.NoError(t, err)
			assert.Equal(t, data, got, "the new content is in place")
		})
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "budgets.json")
	old := []byte(`{"version":1}`)
	require.NoError(t, os.WriteFile(path, old, 0o600))
	require.ErrorIs(t, atomicWriteFileOps(fsync.Ops{File: func(*os.File) error { return syscall.EIO }}, path,
		[]byte(`{"version":2}`)), syscall.EIO)
	got, err := os.ReadFile(path) //nolint:gosec // the test's own temp dir
	require.NoError(t, err)
	assert.Equal(t, old, got, "an EIO leaves the file as it was")
	leftovers, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "and no temp file")
}
