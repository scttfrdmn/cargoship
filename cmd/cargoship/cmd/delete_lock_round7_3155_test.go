package cmd

import (
	"bytes"
	"fmt"
	"io/fs"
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
// not write, or with no state directory, which it couldn't make. A delete
// takes the lock or is refused now, naming the fix. Round 8: its dry run
// makes no state directory. Round 9, item 1: where there is none, and the
// delete can't make it, the dry run went on, saying the delete would make
// it. It gives the delete's refusal, word for word, in every case now.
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
			require.Error(t, err, "a delete that can't take the lock is refused")
			for _, want := range []string{
				"so nothing was deleted", "can't be taken", "can't be told",
				"sudo mkdir -p " + shellarg.Quote(state),
				"chmod 700 " + shellarg.Quote(cargoship) + " " + shellarg.Quote(state),
				"no cargoship process of upload " + id + " is running",
			} {
				assert.ErrorContains(t, err, want)
			}
			assert.Empty(t, warn.String(), "it doesn't warn that it goes on")
			var dry error
			said := captureStdout(t, func() { dry = deleteLocked(id) })
			require.Error(t, dry, "and its dry run says the delete would be refused")
			assert.Equal(t, err.Error(), dry.Error(), "with the same refusal")
			assert.Empty(t, said, "and says nothing else")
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
	err := deleteLockRefusal(&bytes.Buffer{}, deleteScope("u1"), "u1", fmt.Errorf("lock upload u1: %w", resume.ErrLockUnwritable))
	require.Error(t, err)
	assert.ErrorContains(t, err, "so nothing was deleted")
	assert.ErrorContains(t, err, "can't be told")
	assert.ErrorIs(t, err, resume.ErrLockUnwritable)
}

// TestDeleteDryRun_MakesNoStateDirectory pins #3155 review, round 8: a dry
// run of the delete took the lock as the delete does, making the state
// directory, which under sudo, with HOME kept, left a ~/.cargoship/state
// root's, and every later run of the user was refused. The dry run makes no
// state directory now. Where there is none, it says the delete would make
// it, and take the lock there, and goes on; the delete makes it, and takes
// the lock.
//
// Round 9, item 2: the dry run said "No run holds the lock", which a
// missing state directory can't back: a run holds the lock on an open
// file, so one whose state directory was moved aside or removed as it ran
// holds it still. It says only that no lock file was found now, and that
// such a run isn't detected.
func TestDeleteDryRun_MakesNoStateDirectory(t *testing.T) {
	home := emptyHome(t)
	state := filepath.Join(home, ".cargoship", "state")
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	var dry error
	said := captureStdout(t, func() { dry = deleteLocked(id) })
	require.NoError(t, dry, "the delete can make the state directory that isn't there, and take the lock in it")
	for _, want := range []string{
		"No lock file of upload " + id + "'s runs was found under this state directory (" + state + "): it doesn't exist",
		"The delete would create it, then create the lock file there and take the lock",
		"A run of the upload whose state directory was moved or removed while it runs isn't detected",
	} {
		assert.Contains(t, said, want)
	}
	assert.NotContains(t, said, "No run holds the lock", "a missing state directory can't tell that")
	_, err := os.Lstat(filepath.Join(home, ".cargoship"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "the dry run makes nothing")

	locks, err := lockDelete(&bytes.Buffer{}, id)
	require.NoError(t, err, "the delete makes the state directory, and takes the lock there")
	_, err = resume.LockUpload(id)
	var held *resume.UploadLockedError
	assert.ErrorAs(t, err, &held, "the delete holds the lock")
	locks.release()
}

// TestDeleteDryRun_SaysNothingOfAnIDNoRunTakes pins #3155 review, round 8:
// of the locks it takes, the dry run says on stdout only that the delete
// would make a missing state directory. The delete's warning that it goes
// on without the lock of an ID no run takes stays the delete's, as before.
func TestDeleteDryRun_SaysNothingOfAnIDNoRunTakes(t *testing.T) {
	home := emptyHome(t)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".cargoship", "state"), 0o700))
	const id = "a..b"
	require.Error(t, resume.ValidateUploadID(id))
	var dry error
	said := captureStdout(t, func() { dry = deleteLocked(id) })
	require.NoError(t, dry, "no run takes a lock of an ID it refuses")
	assert.Empty(t, said, "the dry run's stdout is its listing: the delete's warning stays the delete's")
}
