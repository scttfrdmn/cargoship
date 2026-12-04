//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// symlinkOnlySource makes a source directory holding n symlinks to a file
// outside it, and nothing else.
func symlinkOnlySource(t *testing.T, n int) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	target := filepath.Join(t.TempDir(), "a.txt")
	require.NoError(t, os.WriteFile(target, []byte("cargoship-test symlink target\n"), 0o600))
	src := t.TempDir()
	for i := 0; i < n; i++ {
		require.NoError(t, os.Symlink(target, filepath.Join(src, fmt.Sprintf("l%d.txt", i))))
	}
	return src
}

// TestUpload_SymlinkOnlyTreeFails pins #1239: a source of symlinks only wrote a
// manifest with 0 files and exited 0 with "Upload complete!". It now fails with
// exit 1, names the links, and writes nothing.
func TestUpload_SymlinkOnlyTreeFails(t *testing.T) {
	e := newUploadEmulator(t)
	src := symlinkOnlySource(t, 5)
	const prefix = "links"

	var err error
	stderr := captureStderr(t, func() { _, err = e.upload(t, src, prefix) })
	require.Error(t, err, "an upload that stores no file from a non-empty source must fail")
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "nothing to upload: 5 symbolic links skipped")
	assert.Contains(t, stderr, "l0.txt\": symbolic link (not followed)")
	assert.Empty(t, e.keys(t, prefix), "no manifest or object may be written")
}

// TestUpload_EmptyTreeStillSucceeds keeps an empty source's behaviour: an empty
// manifest and exit 0. Only a source whose entries were all skipped fails.
func TestUpload_EmptyTreeStillSucceeds(t *testing.T) {
	e := newUploadEmulator(t)
	_, err := e.upload(t, t.TempDir(), "empty")
	require.NoError(t, err)
}

// TestSync_SymlinkOnlyTreeFails is #1239 for sync, which printed "Scanned 0
// files" and "No changes detected" and exited 0.
func TestSync_SymlinkOnlyTreeFails(t *testing.T) {
	e := newUploadEmulator(t)
	src := symlinkOnlySource(t, 3)

	var err error
	stderr := captureStderr(t, func() { err = e.sync(t, src, "sync-links") })
	require.Error(t, err, "a sync of a tree of symlinks only must not report everything up to date")
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "nothing to upload: 3 symbolic links skipped")
	assert.Contains(t, stderr, "l0.txt\": symbolic link (not followed)")
	assert.Empty(t, e.keys(t, "sync-links"))
}

// TestSync_EmptyTreeStillSucceeds: an empty source's sync is what it was, no
// changes and exit 0, when --allow-empty-source says empty is expected. Without
// it the sync fails, since an unmounted share looks empty (#1450).
func TestSync_EmptyTreeStillSucceeds(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.Error(t, e.sync(t, src, "sync-empty"))
	require.NoError(t, e.sync(t, src, "sync-empty", "--allow-empty-source"))
	assert.Empty(t, e.keys(t, "sync-empty"))
}
