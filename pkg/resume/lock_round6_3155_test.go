package resume

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/filelock"
)

// lockSeams swaps the lock's seams for the test: lockFn and lstatFn, each
// left as it is when nil.
func lockSeams(t *testing.T, lockFn func(string, filelock.Options) (*filelock.Lock, error),
	lstatFn func(string) (os.FileInfo, error)) {
	t.Helper()
	oldLock, oldLstat := tryLock, lstat
	t.Cleanup(func() { tryLock, lstat = oldLock, oldLstat })
	if lockFn != nil {
		tryLock = lockFn
	}
	if lstatFn != nil {
		lstat = lstatFn
	}
}

// deniedOpen is the error filelock gives for a lock file it may not open.
func deniedOpen(path string) error {
	return &fs.PathError{Op: "open", Path: path, Err: syscall.EACCES}
}

// lstatSays is an Lstat that answers err for every path.
func lstatSays(err error) func(string) (os.FileInfo, error) {
	return func(path string) (os.FileInfo, error) { return nil, &fs.PathError{Op: "lstat", Path: path, Err: err} }
}

// TestLockUpload_RetriesOnceWhenTheLockFileWentAway pins #3155 review, round
// 6, item 2: a lock file that this user may not open, and that is gone as
// it looks again (its holder released the lock, and removed it, in
// between), was taken for a state directory that can't be searched, which
// a run goes on without the lock for. The lock is tried once more now, and
// taken.
func TestLockUpload_RetriesOnceWhenTheLockFileWentAway(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	tries := 0
	lockSeams(t, func(path string, o filelock.Options) (*filelock.Lock, error) {
		tries++
		if tries == 1 {
			return nil, deniedOpen(path)
		}
		return filelock.TryLock(path, o)
	}, lstatSays(syscall.ENOENT))
	l, err := LockUpload("20261231-00000000000000e1")
	if err != nil {
		t.Fatalf("LockUpload = %v, want the lock, taken on a second try", err)
	}
	_ = l.Release()
	if tries != 2 {
		t.Errorf("tried the lock %d times, want 2", tries)
	}
}

// TestLockUpload_ALockFileThatKeepsGoingAwaySaysToRunAgain: when the second
// try finds the same, whether a run holds the lock can't be told, so it is
// refused, not taken for a directory a run may go on without the lock for,
// and says to run again (#3155 review, round 6, item 2).
func TestLockUpload_ALockFileThatKeepsGoingAwaySaysToRunAgain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	lockSeams(t, func(path string, _ filelock.Options) (*filelock.Lock, error) { return nil, deniedOpen(path) },
		lstatSays(syscall.ENOENT))
	_, err := LockUpload("20261231-00000000000000e2")
	if err == nil || errors.Is(err, ErrLockUnwritable) {
		t.Fatalf("LockUpload = %v, want a refusal that isn't ErrLockUnwritable", err)
	}
	if !strings.Contains(err.Error(), "run this again") {
		t.Errorf("LockUpload = %q, want it to say to run again", err)
	}
}

// TestLockUpload_AnLstatThatFailsOtherwiseIsRefused: a lock file this user
// may not open, which an Lstat can't then see for another fault than a
// permission (EIO), was taken for a directory that can't be searched. It is
// refused now: what is there can't be told (#3155 review, round 6, item 2).
func TestLockUpload_AnLstatThatFailsOtherwiseIsRefused(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	lockSeams(t, func(path string, _ filelock.Options) (*filelock.Lock, error) { return nil, deniedOpen(path) },
		lstatSays(syscall.EIO))
	_, err := LockUpload("20261231-00000000000000e3")
	if err == nil || errors.Is(err, ErrLockUnwritable) {
		t.Fatalf("LockUpload = %v, want a refusal that isn't ErrLockUnwritable", err)
	}
	if !errors.Is(err, syscall.EIO) {
		t.Errorf("LockUpload = %v, want it to give the fault", err)
	}
}

// TestLockUpload_NoHomeDirectorySaysToSetHOME: with no home directory, the
// lock can't be taken (ErrLockUnwritable), and the error says to set HOME
// (#3155 review, round 6).
func TestLockUpload_NoHomeDirectorySaysToSetHOME(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("home", "") // plan9
	_, err := LockUpload("20261231-00000000000000e5")
	if !errors.Is(err, ErrLockUnwritable) {
		t.Fatalf("LockUpload = %v, want ErrLockUnwritable", err)
	}
	if !strings.Contains(err.Error(), "set HOME") {
		t.Errorf("LockUpload = %q, want it to say to set HOME", err)
	}
}
