package manifest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/fsync/fsynctest"
)

// TestHashCache_SaveFsyncsBeforeAndAfterTheRename pins #2959 for the
// incremental scanner's hash cache: Save renamed it into place with no
// fsync, so a power loss could leave it zero-length, and NewHashCache then
// refused it, failing every incremental upload until it was removed. The
// temp file is synced before the rename and the directory after it, and a
// failed sync fails the save.
func TestHashCache_SaveFsyncsBeforeAndAfterTheRename(t *testing.T) {
	dir := t.TempDir()
	cache := func(path string, ops fsync.Ops) *HashCache {
		c, err := NewHashCache(path)
		require.NoError(t, err)
		c.fsync = ops
		c.Set("/data/a.txt", "abc123", 3, time.Unix(1700000000, 0))
		return c
	}
	path := filepath.Join(dir, "hashes.json")
	r, ops := fsynctest.Watch(t, path)
	require.NoError(t, cache(path, ops).Save())
	r.Check()

	boom := errors.New("injected fsync failure")
	other := filepath.Join(dir, "other.json")
	require.ErrorIs(t, cache(other, fsync.Ops{File: func(*os.File) error { return boom }}).Save(), boom)
	_, err := os.Stat(other)
	assert.ErrorIs(t, err, os.ErrNotExist, "a temp file that wasn't synced isn't renamed into place")
	_, err = os.Stat(other + ".tmp")
	assert.ErrorIs(t, err, os.ErrNotExist, "nor left behind")
	// #2960 review round 2: once the cache is renamed into place, a directory
	// sync that fails doesn't fail the save.
	c := cache(path, fsync.Ops{Dir: func(string) error { return boom }})
	c.Set("/data/b.txt", "def456", 3, time.Unix(1700000000, 0))
	require.NoError(t, c.Save())
	reloaded, err := NewHashCache(path)
	require.NoError(t, err)
	assert.Equal(t, 2, reloaded.Len(), "the cache saved holds both entries")
}
