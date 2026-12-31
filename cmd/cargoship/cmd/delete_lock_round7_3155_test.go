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
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestLockDelete_RefusesWhereItCantTakeTheLock pins #3155 review, round 7:
// a delete went on without the lock of the upload's runs where it could
// tell no lock file was there, in a state directory it could search but
// not write, or with no state directory, which it couldn't make. A fresh
// run of the upload goes on without the lock there too, so no lock file
// doesn't mean no run is going. A delete takes the lock or is refused now,
// in a dry run too, with the same refusal, naming the fix.
func TestLockDelete_RefusesWhereItCantTakeTheLock(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode keeps a directory from its owner only on Unix, and never from root")
	}
	for _, c := range []struct {
		name string
		mode func(home, cargoship, state string) (dir string, mode os.FileMode) // the directory to chmod, and its mode
	}{
		{"no lock file, in a state directory it can search but not write", func(_, _, s string) (string, os.FileMode) {
			return s, 0o500
		}},
		{"no state directory, in one it can't write", func(_, c, s string) (string, os.FileMode) {
			_ = os.Remove(s)
			return c, 0o500
		}},
		{"a home directory it can't write", func(h, c, _ string) (string, os.FileMode) {
			_ = os.RemoveAll(c)
			return h, 0o500
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := emptyHome(t)
			cargoship := filepath.Join(home, ".cargoship")
			state := filepath.Join(cargoship, "state")
			require.NoError(t, os.MkdirAll(state, 0o700))
			dir, mode := c.mode(home, cargoship, state)
			require.NoError(t, os.Chmod(dir, mode))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())

			var warn bytes.Buffer
			_, err := lockDelete(&warn, id)
			require.Error(t, err, "a delete that can't take the lock is refused: a fresh run may be going without it")
			for _, want := range []string{
				"so nothing was deleted", "can't be taken", "can't be told",
				"sudo mkdir -p " + shellarg.Quote(state),
				"chmod 700 " + shellarg.Quote(cargoship) + " " + shellarg.Quote(state),
				"no cargoship process of upload " + id + " is running",
			} {
				assert.ErrorContains(t, err, want)
			}
			assert.Empty(t, warn.String(), "it doesn't warn that it goes on")
			dry := deleteLocked(id)
			require.Error(t, dry, "and its dry run says the delete would be refused")
			assert.Equal(t, err.Error(), dry.Error(), "with the same refusal")
			_, err = resume.LoadState(id)
			assert.Error(t, err, "and nothing is made")
		})
	}
}

// TestLockDelete_ADanglingStateDirectoryLinkRefusesTheDryRunAlike pins
// #3155 review, round 7, finding (c): with the state directory a symbolic
// link to nothing, the delete was refused, as it couldn't make the
// directory, but its dry run, which looked for a lock file through the
// link and found none, said it would go on. The dry run takes the lock as
// the delete does now, so both are refused, with the same refusal.
func TestLockDelete_ADanglingStateDirectoryLinkRefusesTheDryRunAlike(t *testing.T) {
	home := emptyHome(t)
	state := filepath.Join(home, ".cargoship", "state")
	require.NoError(t, os.MkdirAll(filepath.Dir(state), 0o700))
	if err := os.Symlink(filepath.Join(home, "gone"), state); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	_, err := lockDelete(&bytes.Buffer{}, id)
	require.Error(t, err, "the lock can't be taken in a state directory that is a link to nothing")
	dry := deleteLocked(id)
	require.Error(t, dry, "so the dry run says the delete would be refused")
	assert.Equal(t, err.Error(), dry.Error(), "with the same refusal")
	assert.ErrorContains(t, err, "isn't a directory")
}

// TestLockDelete_RefusesALockItCantTake: whatever the reason the lock can't
// be taken (resume.ErrLockUnwritable, as after a retry that found the same),
// the delete is refused, and says whether a run holds it can't be told
// (#3155 review, round 7).
func TestLockDelete_RefusesALockItCantTake(t *testing.T) {
	err := deleteLockRefusal(&bytes.Buffer{}, "u1", "u1", fmt.Errorf("lock upload u1: %w", resume.ErrLockUnwritable))
	require.Error(t, err)
	assert.ErrorContains(t, err, "so nothing was deleted")
	assert.ErrorContains(t, err, "can't be told")
	assert.ErrorIs(t, err, resume.ErrLockUnwritable)
}
