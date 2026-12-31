package resume

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/filelock"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
)

// deniedCreate is the error filelock gives when the create of the lock file
// at path is denied and its read-only reopen finds no file: one this user
// may not write was there, and its holder removed it in between, or none
// was there in a directory this user can't write.
func deniedCreate(path string) error {
	return fmt.Errorf("%w: create %s: %w", ErrLockUnwritable, path,
		&fs.PathError{Op: "open", Path: path, Err: syscall.EACCES})
}

// TestLockUpload_RetriesACreateDeniedWhoseFileWentAway pins #3155 review,
// round 7, finding (b): a create of the lock file that was denied, as for a
// lock file root's run left, whose read-only reopen found no file, as its
// holder had just removed it, was never tried again: the error was the
// state directory's, and a delete went on without the lock. It is tried
// once more now, and the lock taken.
func TestLockUpload_RetriesACreateDeniedWhoseFileWentAway(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	tries := 0
	lockSeams(t, func(path string, o filelock.Options) (*filelock.Lock, error) {
		tries++
		if tries == 1 {
			return nil, deniedCreate(path)
		}
		return filelock.TryLock(path, o)
	}, nil)
	l, err := LockUpload("20261231-00000000000000f1")
	if err != nil {
		t.Fatalf("LockUpload = %v, want the lock, taken on a second try", err)
	}
	_ = l.Release()
	if tries != 2 {
		t.Errorf("tried the lock %d times, want 2", tries)
	}
}

// TestLockUpload_ACreateDeniedTwiceIsUnwritable: when the second try is
// denied the same way, the lock can't be taken (ErrLockUnwritable), which
// a fresh run goes on without and a delete is refused for (#3155 review,
// round 7).
func TestLockUpload_ACreateDeniedTwiceIsUnwritable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	tries := 0
	lockSeams(t, func(path string, _ filelock.Options) (*filelock.Lock, error) {
		tries++
		return nil, deniedCreate(path)
	}, nil)
	_, err := LockUpload("20261231-00000000000000f2")
	if !errors.Is(err, ErrLockUnwritable) {
		t.Errorf("LockUpload = %v, want ErrLockUnwritable", err)
	}
	if tries != 2 {
		t.Errorf("tried the lock %d times, want 2", tries)
	}
}

// TestLockUpload_RetriesAStateDirectoryRemovedAsItLocks pins #3155 review,
// round 7, finding (a): a state directory removed between its MkdirAll and
// the lock file's open made the open's create find no directory, which was
// taken for one that can't be written. The lock is tried again, with the
// directory made again, and taken.
func TestLockUpload_RetriesAStateDirectoryRemovedAsItLocks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	tries := 0
	lockSeams(t, func(path string, o filelock.Options) (*filelock.Lock, error) {
		tries++
		if tries == 1 {
			if err := os.Remove(filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
		}
		return filelock.TryLock(path, o)
	}, nil)
	l, err := LockUpload("20261231-00000000000000f3")
	if err != nil {
		t.Fatalf("LockUpload = %v, want the lock, taken on a second try", err)
	}
	_ = l.Release()
}

// TestLockUpload_ALockItCantTakeNamesTheFix: a lock that can't be taken for
// a state directory this user can't search or write, or can't make, says
// so, naming the directory, and a fix that works whatever of it is there,
// at its own path (#3155 review, round 7): a home directory this user can't
// write was given `sudo chown -R "$USER" ~/.cargoship`, which isn't there.
func TestLockUpload_ALockItCantTakeNamesTheFix(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode keeps a directory from its owner only on Unix, and never from root")
	}
	for _, c := range []struct {
		name string
		mode func(home, cargoship, state string) (dir string, mode os.FileMode) // the directory to chmod, and its mode
	}{
		{"a state directory it can search but not write", func(_, _, s string) (string, os.FileMode) { return s, 0o500 }},
		{"a state directory it can't search", func(_, _, s string) (string, os.FileMode) { return s, 0 }},
		{"no state directory, in one it can't write", func(_, c, s string) (string, os.FileMode) {
			_ = os.Remove(s)
			return c, 0o500
		}},
		{"a ~/.cargoship it can't search", func(_, c, _ string) (string, os.FileMode) { return c, 0 }},
		{"a home directory it can't write", func(h, c, _ string) (string, os.FileMode) {
			_ = os.RemoveAll(c)
			return h, 0o500
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			cargoship := filepath.Join(home, ".cargoship")
			state := filepath.Join(cargoship, "state")
			if err := os.MkdirAll(state, 0o700); err != nil {
				t.Fatal(err)
			}
			dir, mode := c.mode(home, cargoship, state)
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			l, err := LockUpload("20261231-00000000000000f4")
			if err == nil {
				_ = l.Release()
				t.Fatal("LockUpload took a lock it can't create")
			}
			if !errors.Is(err, ErrLockUnwritable) {
				t.Errorf("LockUpload = %v, want ErrLockUnwritable", err)
			}
			for _, want := range []string{
				state,
				"sudo mkdir -p " + shellarg.Quote(state),
				`sudo chown -R "$USER" ` + shellarg.Quote(cargoship),
				"chmod 700 " + shellarg.Quote(cargoship) + " " + shellarg.Quote(state),
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("LockUpload = %q, want it to say %q", err, want)
				}
			}
		})
	}
}

// TestLockUpload_ADanglingStateDirectoryLinkIsNoDirectory pins #3155
// review, round 7, finding (c): a state directory that is a symbolic link
// to nothing gave MkdirAll's "file exists", with no way on. It says the
// state directory is there but isn't a directory now, and to move it aside.
func TestLockUpload_ADanglingStateDirectoryLinkIsNoDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	state := filepath.Join(home, ".cargoship", "state")
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "gone"), state); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	l, err := LockUpload("20261231-00000000000000f5")
	if err == nil {
		_ = l.Release()
		t.Fatal("LockUpload took a lock in a state directory that is a link to nothing")
	}
	if !errors.Is(err, ErrLockUnwritable) {
		t.Errorf("LockUpload = %v, want ErrLockUnwritable", err)
	}
	for _, want := range []string{state, "isn't a directory", "mv " + shellarg.Quote(state)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("LockUpload = %q, want it to say %q", err, want)
		}
	}
}
