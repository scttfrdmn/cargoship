package cost

import (
	"errors"
	"os"
	"path/filepath"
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
