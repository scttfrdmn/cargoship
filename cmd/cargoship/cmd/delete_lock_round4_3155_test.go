package cmd

import (
	"bytes"
	"fmt"
	"io"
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

// lockFileOf is the lock file of upload id's runs under this state directory, in the
// state directory of this test's HOME.
func lockFileOf(t *testing.T, id string) string {
	t.Helper()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	return filepath.Join(dir, id+resume.LockExtension)
}

// emptyHome gives the test a home directory of its own that holds nothing,
// on Windows too, and returns it.
func emptyHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

// TestDeleteDryRun_TakesTheLockAsTheDeleteDoes pins #3155 review, round 7:
// a dry run of `cargoship delete` only looked at the lock of the upload's
// runs, which found no lock file through a state directory that is a link
// to nothing, where the delete, which takes the lock, was refused. It takes
// each lock now, as the delete does, and releases it at once, so the two
// reach the same verdict by construction: a lock file a run that crashed
// left is taken, and removed as the dry run releases it, as by a run.
// (Round 4 had it only look, so a run that started as it held the lock
// wasn't refused; that run is refused now, and says to run again.)
func TestDeleteDryRun_TakesTheLockAsTheDeleteDoes(t *testing.T) {
	emptyHome(t)
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	path := lockFileOf(t, id)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	left := []byte("host=elsewhere pid=4242 started=2026-12-30T10:00:00Z\n") // a run that crashed left it
	require.NoError(t, os.WriteFile(path, left, 0o600))
	require.NoError(t, deleteLocked(id), "the run that left the lock file holds no lock")
	_, err := os.Stat(path)
	assert.ErrorIs(t, err, fs.ErrNotExist, "the dry run took the lock, and removed its file as it released it")

	run, err := resume.LockUpload(id) // as a run of the upload holds it
	require.NoError(t, err)
	var held *resume.UploadLockedError
	assert.ErrorAs(t, deleteLocked(id), &held, "a dry run is refused while a run holds the lock")
	require.NoError(t, run.Release())
	require.NoError(t, deleteLocked(id), "and goes on once the run released it")
}

// TestDeleteDryRun_LeavesNoLockFile: the lock a dry run takes is released
// as it ends, and its file removed, as a run's is (#3155 review, round 7).
func TestDeleteDryRun_LeavesNoLockFile(t *testing.T) {
	emptyHome(t)
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	require.NoError(t, deleteLocked(id), "no run of the upload holds its lock")
	_, err := os.Stat(lockFileOf(t, id))
	assert.ErrorIs(t, err, fs.ErrNotExist, "a dry run leaves no lock file")
	l, err := resume.LockUpload(id)
	require.NoError(t, err, "and holds no lock past its end")
	require.NoError(t, l.Release())
}

// TestLockDelete_AnUnopenableLockFileNamesTheWayOn pins #3155 review, round
// 4, item 2: a lock file that is there but can't be opened, as a root-owned
// one a `sudo` run of the upload left, refused the delete with no way on. It
// is still refused, as a run of the upload as root may hold it, in a dry run
// too, with the way on a stale lock has: check that no process of it runs,
// then remove that file.
func TestLockDelete_AnUnopenableLockFileNamesTheWayOn(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode of 0 keeps a file from this process only on Unix, and not from root")
	}
	emptyHome(t)
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	path := lockFileOf(t, id)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Chmod(path, 0))

	var warn bytes.Buffer
	_, err := lockDelete(&warn, id)
	require.Error(t, err, "whether a run holds a lock file that can't be opened can't be told")
	dry := deleteLocked(id)
	require.Error(t, dry, "and the dry run says the delete would be refused")
	for _, e := range []error{err, dry} {
		assert.ErrorContains(t, e, "so nothing was deleted")
		assert.ErrorContains(t, e, "permission denied")
		assert.ErrorContains(t, e, "no cargoship process of upload "+id+" is running")
		assert.ErrorContains(t, e, "rm "+shellarg.Quote(path), "the way on names the file to remove")
	}
	assert.FileExists(t, path)
}

// TestLockDelete_GoesOnForAnIDNoRunTakes pins #3155 review, round 4, item 2:
// a delete of an upload whose ID resume.ValidateUploadID rejects was refused
// for the lock. No run of it under this state directory holds one, as a run checks its
// ID too, so the delete goes on without it, and says so, in a dry run too.
func TestLockDelete_GoesOnForAnIDNoRunTakes(t *testing.T) {
	home := emptyHome(t)
	const id = "a..b"
	require.Error(t, resume.ValidateUploadID(id))
	var warn bytes.Buffer
	_, err := lockDelete(&warn, id)
	require.NoError(t, err, "no run of an upload of this ID holds a lock")
	assert.Contains(t, warn.String(), "goes on without the lock", "and the delete says so")
	assert.NoError(t, deleteLocked(id), "so a dry run says nothing refuses it")
	_, err = os.Stat(filepath.Join(home, ".cargoship", "state"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "and creates nothing")
}

// TestDeleteDryRun_AgreesWithTheDeleteOnAnEmptyLockFile pins #3155 review,
// round 5, item 1: a run that crashed between creating its lock file and
// writing its record leaves it empty, and the dry run took any empty lock
// file to be held, so it said the delete would be refused, every time,
// while the delete took the lock and went ahead. The dry run looks at its
// lock now, as at any other, so both go ahead.
func TestDeleteDryRun_AgreesWithTheDeleteOnAnEmptyLockFile(t *testing.T) {
	emptyHome(t)
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	path := lockFileOf(t, id)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, nil, 0o600)) // as a run that crashed leaves it

	assert.NoError(t, deleteLocked(id), "no process holds the lock, so the dry run says nothing refuses the delete")
	locks, err := lockDelete(io.Discard, id)
	require.NoError(t, err, "as the delete, which takes the lock")
	locks.release()
}
