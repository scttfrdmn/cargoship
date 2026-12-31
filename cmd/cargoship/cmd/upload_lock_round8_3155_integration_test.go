//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
)

// TestUpload_RefusesWhenItCantTakeTheLock pins #3155 review, round 8: a
// fresh upload whose state directory this user can't write went on without
// the lock of its runs, with a warning, and left no lock file. Once the
// directory was fixed, as the warning said, while the upload still ran, a
// delete of it took a lock that nothing held, and deleted what the upload
// was storing. Every run takes the lock or is refused now, before it stores
// anything, naming the fix, as the delete does.
func TestUpload_RefusesWhenItCantTakeTheLock(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode keeps a directory from its owner only on Unix, and never from root")
	}
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 3155 upload lock\n"), 0o600))
	prefix := fmt.Sprintf("upload-lock-3155-%d", time.Now().UnixNano())
	home := emptyHome(t)
	state := filepath.Join(home, ".cargoship", "state")
	require.NoError(t, os.MkdirAll(state, 0o700))
	require.NoError(t, os.Chmod(state, 0o500))
	t.Cleanup(func() { _ = os.Chmod(state, 0o700) })

	out, err := e.upload(t, src, prefix)
	require.Error(t, err, "an upload that can't take its lock must be refused: %s", out)
	assert.ErrorContains(t, err, "nothing was stored")
	assert.ErrorContains(t, err, "chmod 700 "+shellarg.Quote(filepath.Dir(state))+" "+shellarg.Quote(state),
		"it names the fix, at the directory's own path")
	assert.NotContains(t, out, "runs without the lock")
	assert.Empty(t, e.keys(t, prefix), "and stores nothing")

	require.NoError(t, os.Chmod(state, 0o700))
	out, err = e.upload(t, src, prefix)
	require.NoError(t, err, "with the directory this user's again, the upload goes on: %s", out)
	assert.NotEmpty(t, e.keys(t, prefix))
}
