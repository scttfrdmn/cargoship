package pipeline

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/fsync/fsynctest"
)

// TestWriteLegacyKeys_FsyncsBeforeAndAfterTheRename pins #2959 for the file
// of legacy keys a sweep kept, for the cleanup by hand: it was renamed into
// place with no fsync, so a power loss could leave it zero-length, naming
// none of the objects left to remove. The temp file is synced before the
// rename and the directory after it, and a failed sync fails the write.
func TestWriteLegacyKeys_FsyncsBeforeAndAfterTheRename(t *testing.T) {
	dir, err := legacyKeysDir()
	require.NoError(t, err)
	kept := []sweptObject{{key: "p/uploads/u/a.txt"}}
	path := filepath.Join(dir, "u2959.txt")
	t.Cleanup(func() { _ = os.Remove(path) })
	r, ops := fsynctest.Watch(t, path)
	file, _, err := writeLegacyKeysOps(ops, "u2959", kept, nil)
	require.NoError(t, err)
	assert.Equal(t, path, file)
	r.Check()

	boom := errors.New("injected fsync failure")
	other := filepath.Join(dir, "v2959.txt")
	t.Cleanup(func() { _ = os.Remove(other) })
	_, _, err = writeLegacyKeysOps(fsync.Ops{File: func(*os.File) error { return boom }}, "v2959", kept, nil)
	require.ErrorIs(t, err, boom)
	_, err = os.Stat(other)
	assert.ErrorIs(t, err, os.ErrNotExist, "a temp file that wasn't synced isn't renamed into place")
	leftovers, err := filepath.Glob(filepath.Join(dir, "v2959.*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "nor left behind")
	// #2960 review round 2, item 2: once the file is renamed into place, a
	// directory sync that fails returned "" and an error, so the report left
	// out the path of a keys file that is there. It returns the file now.
	file, _, err = writeLegacyKeysOps(fsync.Ops{Dir: func(string) error { return boom }}, "u2959", kept, nil)
	require.NoError(t, err)
	assert.Equal(t, path, file)
}
