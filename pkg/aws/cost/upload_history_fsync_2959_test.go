package cost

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

// TestUploadHistory_SaveFsyncsBeforeAndAfterTheRename pins #2959 for the
// opt-in upload history: it was renamed into place with no fsync, so a power
// loss could leave it zero-length, and every later load refused it. The temp
// file is synced before the rename and the directory after it, and a failed
// sync fails the append.
func TestUploadHistory_SaveFsyncsBeforeAndAfterTheRename(t *testing.T) {
	dir := t.TempDir()
	store := func(path string, ops fsync.Ops) *UploadHistoryStore {
		return &UploadHistoryStore{enabled: true, path: path, max: 10, fsync: ops}
	}
	path := filepath.Join(dir, "upload-history.json")
	r, ops := fsynctest.Watch(t, path)
	require.NoError(t, store(path, ops).Append(sampleOutcome("u1", time.Now())))
	r.Check()

	boom := errors.New("injected fsync failure")
	other := filepath.Join(dir, "other.json")
	require.ErrorIs(t, store(other, fsync.Ops{File: func(*os.File) error { return boom }}).Append(sampleOutcome("u1", time.Now())), boom)
	_, err := os.Stat(other)
	assert.ErrorIs(t, err, os.ErrNotExist, "a temp file that wasn't synced isn't renamed into place")
	leftovers, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "nor left behind")
	// #2960 review round 2: once the file is renamed into place, a directory
	// sync that fails doesn't fail the append.
	require.NoError(t, store(path, fsync.Ops{Dir: func(string) error { return boom }}).Append(sampleOutcome("u2", time.Now())))
	got, err := store(path, fsync.Ops{}).LoadOutcomes()
	require.NoError(t, err)
	require.Len(t, got, 2, "the history holds the outcome appended")
}
