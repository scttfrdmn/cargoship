package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	// #2960 review round 2: once the list is renamed into place, a directory
	// sync that fails doesn't fail the save; it is a warning.
	var warnings []string
	u = &unfinishedUploads{path: path, fsync: fsync.Ops{Dir: func(string) error { return boom }},
		warn: func(msg string) { warnings = append(warnings, msg) }}
	require.NoError(t, u.save())
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "couldn't be synced")
	assert.Contains(t, warnings[0], boom.Error())
}

// TestUnfinishedUploads_ADirectorySyncFailureKeepsTheUploadAdded pins #2960
// review round 2, item 1: a directory sync that failed after the rename made
// save return an error, so add rolled the list in memory back to one the
// file no longer matched, and the next save dropped the upload just retired,
// the loss #2959 is about. add keeps it now, and so does the next save.
func TestUnfinishedUploads_ADirectorySyncFailureKeepsTheUploadAdded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unfinished-uploads.json")
	boom := errors.New("injected fsync failure")
	u := &unfinishedUploads{path: path, fsync: fsync.Ops{Dir: func(string) error { return boom }},
		warn: func(string) {}}
	a := unfinishedUpload{UploadID: "a", Bucket: "b", Prefix: "p", WriterID: "w1"}
	assert.NoError(t, u.add(a))
	assert.True(t, u.has(a), "the list in memory keeps the upload added")

	u.fsync = fsync.Ops{}
	b := unfinishedUpload{UploadID: "b", Bucket: "b", Prefix: "p", WriterID: "w1"}
	require.NoError(t, u.add(b))
	saved, _, err := loadUnfinishedUploadsAt(path)
	require.NoError(t, err)
	assert.True(t, saved.has(a), "the next save keeps the upload added before")
	assert.True(t, saved.has(b))
}

// TestUnfinishedUploads_ADirectorySyncFailureStillWarnsOfALooseMode pins
// #2960 review round 2, item 4 for the list: a directory sync that failed
// after the rename returned before the warning that other users may read the
// list. It is given now, with the sync's.
func TestUnfinishedUploads_ADirectorySyncFailureStillWarnsOfALooseMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unfinished-uploads.json")
	var warnings []string
	u := &unfinishedUploads{path: path,
		chmod: func(string, os.FileMode) error { return errors.New("injected chmod failure") },
		fsync: fsync.Ops{Dir: func(string) error { return errors.New("injected fsync failure") }},
		warn:  func(msg string) { warnings = append(warnings, msg) }}
	assert.NoError(t, u.save())
	joined := strings.Join(warnings, "\n")
	assert.Contains(t, joined, "other users of this machine may be able to read it")
	assert.Contains(t, joined, "injected chmod failure")
	assert.Contains(t, joined, "couldn't be synced")
}
