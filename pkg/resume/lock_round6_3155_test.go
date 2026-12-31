package resume

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/filelock"
)

// lockSeams swaps the lock's seams for the test: lockFn, probeFn and
// lstatFn, each left as it is when nil.
func lockSeams(t *testing.T, lockFn func(string, filelock.Options) (*filelock.Lock, error),
	probeFn func(string, filelock.Options) (*filelock.HeldError, error), lstatFn func(string) (os.FileInfo, error)) {
	t.Helper()
	oldLock, oldProbe, oldLstat := tryLock, probeLock, lstat
	t.Cleanup(func() { tryLock, probeLock, lstat = oldLock, oldProbe, oldLstat })
	if lockFn != nil {
		tryLock = lockFn
	}
	if probeFn != nil {
		probeLock = probeFn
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
	}, nil, lstatSays(syscall.ENOENT))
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
// and says to run again (#3155 review, round 6, item 2). So is a look.
func TestLockUpload_ALockFileThatKeepsGoingAwaySaysToRunAgain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	lockSeams(t, func(path string, _ filelock.Options) (*filelock.Lock, error) { return nil, deniedOpen(path) },
		func(path string, _ filelock.Options) (*filelock.HeldError, error) { return nil, deniedOpen(path) },
		lstatSays(syscall.ENOENT))
	_, err := LockUpload("20261231-00000000000000e2")
	probe := ProbeUpload("20261231-00000000000000e2")
	for _, got := range []error{err, probe} {
		if got == nil || errors.Is(got, ErrLockUnwritable) {
			t.Errorf("= %v, want a refusal that isn't ErrLockUnwritable", got)
			continue
		}
		if !strings.Contains(got.Error(), "run this again") {
			t.Errorf("= %q, want it to say to run again", got)
		}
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
		func(path string, _ filelock.Options) (*filelock.HeldError, error) { return nil, deniedOpen(path) },
		lstatSays(syscall.EIO))
	_, err := LockUpload("20261231-00000000000000e3")
	probe := ProbeUpload("20261231-00000000000000e3")
	for _, got := range []error{err, probe} {
		if got == nil || errors.Is(got, ErrLockUnwritable) {
			t.Errorf("= %v, want a refusal that isn't ErrLockUnwritable", got)
			continue
		}
		if !errors.Is(got, syscall.EIO) {
			t.Errorf("= %v, want it to give the fault", got)
		}
	}
}

// TestLockUpload_SaysNoLockIsHeldOnlyWhereNoneCanBe pins the split of #3155
// review, round 6: ErrLockUnwritable, which a run goes on without the lock
// for, wraps ErrNoLockHeld, which a delete goes on without it for, only
// where no run can hold the lock: no lock file is in a state directory this
// user can search, or there is no state directory. A state directory it
// can't search, one it can't tell is there, or no home directory, can hold
// a held lock it can't see.
func TestLockUpload_SaysNoLockIsHeldOnlyWhereNoneCanBe(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode keeps a directory from its owner only on Unix, and never from root")
	}
	for _, c := range []struct {
		name string
		mode func(state string) (dir string, mode os.FileMode) // the directory to chmod, and its mode
		none bool                                              // whether no run can hold the lock
	}{
		{"no lock file, in a state directory it can search", func(s string) (string, os.FileMode) { return s, 0o500 }, true},
		{"no state directory, in a directory it can search", func(s string) (string, os.FileMode) {
			_ = os.Remove(s)
			return filepath.Dir(s), 0o500
		}, true},
		{"a state directory it can't search", func(s string) (string, os.FileMode) { return s, 0 }, false},
		{"a state directory it can't tell is there", func(s string) (string, os.FileMode) {
			_ = os.Remove(s)
			return filepath.Dir(s), 0
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			state := filepath.Join(home, ".cargoship", "state")
			if err := os.MkdirAll(state, 0o700); err != nil {
				t.Fatal(err)
			}
			dir, mode := c.mode(state)
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			const id = "20261231-00000000000000e4"
			l, err := LockUpload(id)
			if err == nil {
				_ = l.Release()
				t.Fatal("LockUpload took a lock it can't create")
			}
			if !errors.Is(err, ErrLockUnwritable) || errors.Is(err, ErrNoLockHeld) != c.none {
				t.Errorf("LockUpload = %v, want ErrLockUnwritable, and ErrNoLockHeld %v", err, c.none)
			}
			probe := ProbeUpload(id)
			if c.none && probe != nil {
				t.Errorf("ProbeUpload = %v, want nil: no lock file is there", probe)
			}
			if !c.none && (!errors.Is(probe, ErrLockUnwritable) || errors.Is(probe, ErrNoLockHeld)) {
				t.Errorf("ProbeUpload = %v, want ErrLockUnwritable, without ErrNoLockHeld", probe)
			}
		})
	}
}

// TestLockUpload_NoHomeDirectoryCantTellNoLockIsHeld: with no home
// directory, a run goes on without the lock (ErrLockUnwritable), but a
// delete can't tell no run holds it (no ErrNoLockHeld), and the error says
// to set HOME (#3155 review, round 6).
func TestLockUpload_NoHomeDirectoryCantTellNoLockIsHeld(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("home", "") // plan9
	const id = "20261231-00000000000000e5"
	_, err := LockUpload(id)
	for _, got := range []error{err, ProbeUpload(id)} {
		if !errors.Is(got, ErrLockUnwritable) || errors.Is(got, ErrNoLockHeld) {
			t.Errorf("= %v, want ErrLockUnwritable, without ErrNoLockHeld", got)
		}
		if got != nil && !strings.Contains(got.Error(), "set HOME") {
			t.Errorf("= %q, want it to say to set HOME", got)
		}
	}
}

// TestLockUpload_AStateDirectoryAnLstatCantSeeIsRefused: a state directory
// MkdirAll can't make, which an Lstat can't then see for another fault than
// a permission (EIO), may be there, holding a held lock: ErrNoLockHeld is
// for none there (#3155 review, round 6).
func TestLockUpload_AStateDirectoryAnLstatCantSeeIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode keeps a directory from its owner only on Unix, and never from root")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	parent := filepath.Join(home, ".cargoship")
	if err := os.MkdirAll(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	lockSeams(t, nil, nil, lstatSays(syscall.EIO))
	_, err := LockUpload("20261231-00000000000000e6")
	if !errors.Is(err, ErrLockUnwritable) || errors.Is(err, ErrNoLockHeld) {
		t.Errorf("LockUpload = %v, want ErrLockUnwritable, without ErrNoLockHeld", err)
	}
}
