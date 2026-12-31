package cmd

import (
	"bytes"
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

// stateDirOfMode gives the test a home directory of its own whose state
// directory is there with mode, and returns it. It skips on Windows, whose
// directories take their permissions from ACLs a mode doesn't set, and for
// root, whom a mode doesn't keep out.
func stateDirOfMode(t *testing.T, mode os.FileMode) string {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode keeps a directory from its owner only on Unix, and never from root")
	}
	home := emptyHome(t)
	dir := filepath.Join(home, ".cargoship", "state")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.Chmod(dir, mode))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	return dir
}

// TestLockDelete_ADirectoryItCantSearchIsRefused pins #3155 review, round 6,
// item 1: a delete went on without the lock of the upload's runs when the
// state directory was there but this user couldn't search it, as one a run
// under sudo made root's, 0700: whether a run of the upload holds the lock
// can't be told then, so the lock failed open. The delete is refused now,
// in a dry run too, naming the directory, its fix, and that no process of
// the upload may be running.
func TestLockDelete_ADirectoryItCantSearchIsRefused(t *testing.T) {
	dir := stateDirOfMode(t, 0)
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	var warn bytes.Buffer
	_, err := lockDelete(&warn, id)
	require.Error(t, err, "whether a run holds the lock in a directory it can't search can't be told")
	dry := deleteLocked(id)
	require.Error(t, dry, "and the dry run says the delete would be refused")
	for _, e := range []error{err, dry} {
		assert.ErrorContains(t, e, "so nothing was deleted")
		assert.ErrorContains(t, e, "can't be told")
		assert.ErrorContains(t, e, dir, "it names the directory")
		assert.ErrorContains(t, e, "chmod 700 "+shellarg.Quote(filepath.Dir(dir))+" "+shellarg.Quote(dir),
			"and its fix, at its own path")
		assert.ErrorContains(t, e, "no cargoship process of upload "+id+" is running")
	}
}

// TestLockDelete_NoHomeDirectoryIsRefused: with no home directory to find
// the state directory in, whether a run of the upload holds the lock can't
// be told, so a delete is refused, in a dry run too, where a run goes on
// without the lock (#3155 review, round 6).
func TestLockDelete_NoHomeDirectoryIsRefused(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("home", "") // plan9
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	_, err := lockDelete(&bytes.Buffer{}, id)
	assert.ErrorContains(t, err, "can't be told")
	assert.ErrorContains(t, err, "set HOME", "and it names the fix")
	assert.ErrorContains(t, deleteLocked(id), "can't be told")
}
