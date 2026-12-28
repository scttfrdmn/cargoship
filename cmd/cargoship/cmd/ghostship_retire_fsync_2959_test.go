package cmd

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

// TestUnfinishedUploads_SaveFsyncsBeforeAndAfterTheRename pins #2959 for the
// agent's list of unfinished uploads: save synced the temp file but not the
// directory after the rename, so a power loss could bring back the list
// before it, without the upload just added, which then went unreported. The
// directory is synced after the rename now, and a failed sync of either
// fails the save.
func TestUnfinishedUploads_SaveFsyncsBeforeAndAfterTheRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "unfinished-uploads.json")
	r, ops := fsynctest.Watch(t, path)
	u := &unfinishedUploads{path: path, fsync: ops, Uploads: []unfinishedUpload{{}}}
	require.NoError(t, u.save())
	r.Check()

	boom := errors.New("injected fsync failure")
	other := filepath.Join(dir, "other.json")
	u = &unfinishedUploads{path: other, fsync: fsync.Ops{File: func(*os.File) error { return boom }}}
	require.ErrorIs(t, u.save(), boom)
	_, err := os.Stat(other)
	assert.ErrorIs(t, err, os.ErrNotExist, "a temp file that wasn't synced isn't renamed into place")
	leftovers, err := filepath.Glob(filepath.Join(dir, "*.tmp-*"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "nor left behind")
	u = &unfinishedUploads{path: path, fsync: fsync.Ops{Dir: func(string) error { return boom }}}
	require.ErrorIs(t, u.save(), boom)
}
