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

// lockFileOf is the lock file of upload id's runs on this machine, in the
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

// TestDeleteDryRun_LeavesTheLockToARunOfTheUpload pins #3155 review, round
// 4, item 1: a dry run of `cargoship delete` took the lock of the upload's
// runs on this machine, and released it, which created the lock file, and
// removed it, so a run of the upload that started then was refused, naming
// the dry run's process. A dry run only looks now: it opens a lock file
// that is there, and takes a shared lock of it, at once released. Round 5:
// it looks at an empty lock file too, as a real lock finds it, so a run
// whose lock file it opens between the run's creating and locking it is
// refused, the race the review accepted. That refusal names no process, as
// the look records none, and says to run again in a moment.
func TestDeleteDryRun_LeavesTheLockToARunOfTheUpload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows lock file a look has open isn't removed as its run releases it, so the next run's " +
			"refusal, when it meets a look, names the run before it")
	}
	emptyHome(t)
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	stop, done := make(chan struct{}), make(chan struct{})
	looks := 0
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_ = deleteLocked(id) // a dry run of the delete, again and again
				looks++
			}
		}
	}()
	var refused []error
	for range 2000 {
		l, err := resume.LockUpload(id) // a run of the upload, again and again
		if err != nil {
			refused = append(refused, err)
			continue
		}
		require.NoError(t, l.Release())
	}
	close(stop)
	<-done
	require.Positive(t, looks)
	t.Logf("%d of 2000 runs met a look as they took the lock, over %d looks", len(refused), looks)
	for _, err := range refused {
		var held *resume.UploadLockedError
		require.ErrorAs(t, err, &held, "a run is refused only as it meets a look, as by any holder")
		assert.Zero(t, held.PID, "a look records no process, so the refusal names none: %v", err)
		assert.ErrorContains(t, err, "run this again in a moment", "and says to run again")
	}
}

// TestDeleteDryRun_CreatesNothing pins #3155 review, round 4, item 1: a dry
// run created the state directory, and wrote its own record in a lock file
// that a run left, then removed it. It creates nothing now, and leaves a lock
// file as it finds it.
func TestDeleteDryRun_CreatesNothing(t *testing.T) {
	home := emptyHome(t)
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	require.NoError(t, deleteLocked(id), "no run of the upload holds its lock")
	_, err := os.Stat(filepath.Join(home, ".cargoship", "state"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "a dry run must create no state directory")

	path := lockFileOf(t, id)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	left := []byte("host=elsewhere pid=4242 started=2026-12-30T10:00:00Z\n") // a run that crashed left it
	require.NoError(t, os.WriteFile(path, left, 0o600))
	require.NoError(t, deleteLocked(id), "the run that left the lock file holds no lock")
	got, err := os.ReadFile(path)
	require.NoError(t, err, "a dry run must leave a lock file that is there")
	assert.Equal(t, string(left), string(got), "and as it found it")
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
// for the lock. No run of it on this machine holds one, as a run checks its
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
