//go:build integration && unix

package cmd

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDelete_DryRunIsRefusedWhereTheDeleteCantMakeTheStateDirectory pins
// #3155 review, round 9, item 1. With a home directory that isn't there,
// in one this user can't write (as the Debian system user's
// HOME=/nonexistent), `cargoship delete --dry-run` said the delete would
// make the state directory, and exited 0. The delete, whose MkdirAll
// can't, was refused, exit 1. The dry run is refused alike now, for the
// same reason, and neither makes anything or deletes anything.
func TestDelete_DryRunIsRefusedWhereTheDeleteCantMakeTheStateDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a mode never keeps a directory from root")
	}
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 3155 round 9\n"), 0o600))
	prefix := fmt.Sprintf("delete-dry-r9-3155-%d", time.Now().UnixNano())
	id := e.uploadedIDWith(t, src, prefix)
	before := e.keys(t, prefix)
	ro := t.TempDir()
	require.NoError(t, os.Chmod(ro, 0o500))
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	home := filepath.Join(ro, "nonexistent")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	const why = "can't be searched or written by this user"

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.Error(t, err, "the dry run of a delete that would be refused exits 1: %s", out)
	assert.Equal(t, 1, ExitCode(err), "%v", err)
	assert.Contains(t, out, "⛔ This delete would be REFUSED")
	assert.Contains(t, out, why)
	assert.NotContains(t, out, "No lock file of upload", "it doesn't say the delete would make the directory")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, "the delete can't make the state directory: %s", out)
	assert.Equal(t, 1, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "nothing was deleted")
	assert.ErrorContains(t, err, why)
	_, err = os.Lstat(home)
	assert.ErrorIs(t, err, fs.ErrNotExist, "neither makes anything")
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing may be deleted")
}
