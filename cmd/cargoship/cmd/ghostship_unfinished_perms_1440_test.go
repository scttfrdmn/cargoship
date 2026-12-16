package cmd

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUnfinishedUploads_TightensItsDirectory pins #1440 for the ghostship
// agent's list of unfinished uploads, which names each upload's bucket,
// prefix and source: its directory was made 0700 only when the save created
// it, so one an older version made 0755 stayed so. The save tightens it now.
// Windows has no Unix mode bits to check.
func TestUnfinishedUploads_TightensItsDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows doesn't keep Unix mode bits")
	}
	dir := filepath.Join(t.TempDir(), "ghostship", "w1")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.Chmod(dir, 0o755)) //nolint:gosec // the old mode, under test
	path := filepath.Join(dir, "unfinished-uploads.json")
	u, _, err := loadUnfinishedUploadsAt(path)
	require.NoError(t, err)
	var warned []string
	u.warn = func(msg string) { warned = append(warned, msg) }

	require.NoError(t, u.add(unfinishedUpload{UploadID: "a", Bucket: "b", Prefix: "p", WriterID: "w1", RetiredAt: time.Now()}))
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, "0700", fmt.Sprintf("%04o", info.Mode().Perm()), "the list's directory")
	info, err = os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, "0600", fmt.Sprintf("%04o", info.Mode().Perm()), "the list")
	assert.Empty(t, warned)
}

// TestUnfinishedUploads_SavesWhatItCantMakePrivate pins #1440's fallback for
// the list, as for the resume state: a directory whose mode can't be set (one
// another user owns, or a file system that keeps no modes) doesn't fail the
// save. The list is saved, and the agent warns once that other users may read
// it, and only once it is saved.
func TestUnfinishedUploads_SavesWhatItCantMakePrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ghostship", "w1")
	path := filepath.Join(dir, "unfinished-uploads.json")
	u, _, err := loadUnfinishedUploadsAt(path)
	require.NoError(t, err)
	var warned []string
	u.warn = func(msg string) { warned = append(warned, msg) }
	u.chmod = func(name string, _ os.FileMode) error {
		return &fs.PathError{Op: "chmod", Path: name, Err: fs.ErrPermission}
	}

	a := unfinishedUpload{UploadID: "a", Bucket: "b", Prefix: "p", WriterID: "w1", RetiredAt: time.Now()}
	require.NoError(t, u.add(a))
	require.NoError(t, u.add(unfinishedUpload{UploadID: "c", Bucket: "b", Prefix: "p", WriterID: "w1", RetiredAt: time.Now()}))
	again, _, err := loadUnfinishedUploadsAt(path)
	require.NoError(t, err)
	assert.Len(t, again.Uploads, 2, "the list is saved")
	require.Len(t, warned, 1, "one warning an agent: %q", warned)
	assert.Contains(t, warned[0], path)
	assert.Contains(t, warned[0], "other users of this machine may be able to read it")
	assert.Contains(t, warned[0], dir)

	// A save that fails warns of nothing saved: here a directory is where the
	// list goes.
	failing, _, err := loadUnfinishedUploadsAt(filepath.Join(t.TempDir(), "list"))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(failing.path, "x"), 0o700))
	failing.warn, failing.chmod = u.warn, u.chmod
	warned = nil
	require.Error(t, failing.add(a))
	assert.Empty(t, warned, "a save that failed warned of a saved list")
}
