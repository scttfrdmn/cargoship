package resume

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
)

// treeOf3155 is every path under base, so a test can tell that a dry run
// made nothing there.
func treeOf3155(t *testing.T, base string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(base, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

// TestLockUploadExisting_RefusesWhatLockUploadWould pins #3155 review,
// round 9, item 1: with the state directory missing, LockUploadExisting,
// the dry run's, said the delete would make it, where the delete's
// MkdirAll couldn't: a home directory that isn't there, in one this user
// can't write (as the Debian system user's HOME=/nonexistent), a home
// directory or ~/.cargoship this user can't write, or a ~/.cargoship that
// is a symbolic link to nothing, or a file. So the dry run exited 0 where
// the delete is refused. It gives the delete's refusal now, word for word,
// and still makes nothing.
func TestLockUploadExisting_RefusesWhatLockUploadWould(t *testing.T) {
	modes := runtime.GOOS != "windows" && os.Geteuid() != 0
	dir := func(t *testing.T, path string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
	}
	for _, c := range []struct {
		name  string
		modes bool                                   // whether it needs a mode to keep a directory from its owner
		home  func(t *testing.T, base string) string // the home directory, made as the case needs
	}{
		{"a home directory that isn't there, in one it can't write", true, func(t *testing.T, base string) string {
			dir(t, filepath.Join(base, "ro"), 0o500)
			return filepath.Join(base, "ro", "nonexistent")
		}},
		{"a home directory it can't write", true, func(t *testing.T, base string) string {
			dir(t, filepath.Join(base, "home"), 0o500)
			return filepath.Join(base, "home")
		}},
		{"no state directory, in a ~/.cargoship it can't write", true, func(t *testing.T, base string) string {
			dir(t, filepath.Join(base, "home", ".cargoship"), 0o500)
			return filepath.Join(base, "home")
		}},
		{"a ~/.cargoship that is a symbolic link to nothing", false, func(t *testing.T, base string) string {
			dir(t, filepath.Join(base, "home"), 0o700)
			if err := os.Symlink(filepath.Join(base, "gone"), filepath.Join(base, "home", ".cargoship")); err != nil {
				t.Skipf("can't make a symbolic link here: %v", err)
			}
			return filepath.Join(base, "home")
		}},
		{"a ~/.cargoship that is a file", false, func(t *testing.T, base string) string {
			dir(t, filepath.Join(base, "home"), 0o700)
			if err := os.WriteFile(filepath.Join(base, "home", ".cargoship"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(base, "home")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.modes && !modes {
				t.Skip("a mode keeps a directory from its owner only on Unix, and never from root")
			}
			base := t.TempDir()
			home := c.home(t, base)
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			const id = "20261231-00000000000000f9"
			before := treeOf3155(t, base)

			l, dry := LockUploadExisting(id)
			if dry == nil {
				_ = l.Release()
				t.Fatal("the dry run took a lock the delete can't")
			}
			var missing *NoStateDirError
			if errors.As(dry, &missing) {
				t.Fatalf("the dry run says the delete would make %s, which it can't: %v", missing.Dir, dry)
			}
			if after := treeOf3155(t, base); !slices.Equal(before, after) {
				t.Errorf("the dry run made something: before %q, after %q", before, after)
			}
			l, del := LockUpload(id)
			if del == nil {
				_ = l.Release()
				t.Fatal("the delete took the lock, so the case doesn't test a refusal")
			}
			if dry.Error() != del.Error() {
				t.Errorf("the dry run's refusal isn't the delete's:\n dry run: %v\n delete:  %v", dry, del)
			}
			if !errors.Is(dry, ErrLockUnwritable) {
				t.Errorf("LockUploadExisting = %v, want ErrLockUnwritable", dry)
			}
		})
	}
}

// TestLockUploadExisting_SeesAFileAboveTheStateDirectoryAsOnWindows pins
// #3155 review, round 9, item 1, on Windows: there, a Stat of a path under
// a file finds no path (ERROR_PATH_NOT_FOUND, which is fs.ErrNotExist),
// where Unix finds one that isn't a directory. So with ~/.cargoship a file,
// the dry run said the delete would make the state directory, where the
// delete's MkdirAll finds the file and is refused. The dry run finds it
// too now. Stat and Lstat answer here as Windows' do.
func TestLockUploadExisting_SeesAFileAboveTheStateDirectoryAsOnWindows(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cargoship := filepath.Join(home, ".cargoship")
	if err := os.WriteFile(cargoship, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	asWindows := func(op string, next func(string) (fs.FileInfo, error)) func(string) (fs.FileInfo, error) {
		return func(name string) (fs.FileInfo, error) {
			if strings.HasPrefix(name, cargoship+string(filepath.Separator)) {
				return nil, &fs.PathError{Op: op, Path: name, Err: syscall.ENOENT}
			}
			return next(name)
		}
	}
	oldStat, oldLstat := stat, lstat
	stat, lstat = asWindows("stat", os.Stat), asWindows("lstat", os.Lstat)
	t.Cleanup(func() { stat, lstat = oldStat, oldLstat })

	l, err := LockUploadExisting("20261231-00000000000000fa")
	if err == nil {
		_ = l.Release()
		t.Fatal("the dry run took a lock under a file")
	}
	var missing *NoStateDirError
	if errors.As(err, &missing) {
		t.Fatalf("the dry run says the delete would make %s, under a file: %v", missing.Dir, err)
	}
	if !errors.Is(err, ErrLockUnwritable) {
		t.Errorf("LockUploadExisting = %v, want ErrLockUnwritable", err)
	}
	for _, want := range []string{cargoship + " is there but isn't a directory", "mv " + shellarg.Quote(cargoship)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("LockUploadExisting = %q, want it to say %q", err, want)
		}
	}
}

// TestLockUploadExisting_NoLockFileWhereTheDeleteWouldMakeTheDirectory
// guards #3155 review, round 9, item 1: where the delete's MkdirAll would
// make the state directory, the dry run says it isn't there (a
// *NoStateDirError), and makes nothing; and the delete makes it, and takes
// the lock.
func TestLockUploadExisting_NoLockFileWhereTheDeleteWouldMakeTheDirectory(t *testing.T) {
	for _, c := range []struct {
		name string
		home func(t *testing.T, base string) string
	}{
		{"a home directory with no ~/.cargoship", func(t *testing.T, base string) string {
			if err := os.Mkdir(filepath.Join(base, "home"), 0o700); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(base, "home")
		}},
		{"a ~/.cargoship with no state directory", func(t *testing.T, base string) string {
			if err := os.MkdirAll(filepath.Join(base, "home", ".cargoship"), 0o700); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(base, "home")
		}},
		{"a home directory that isn't there, in one it can write", func(_ *testing.T, base string) string {
			return filepath.Join(base, "home")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			home := c.home(t, base)
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			const id = "20261231-00000000000000fb"
			before := treeOf3155(t, base)
			l, err := LockUploadExisting(id)
			if err == nil {
				_ = l.Release()
				t.Fatal("the dry run took a lock in a state directory that isn't there")
			}
			var missing *NoStateDirError
			if !errors.As(err, &missing) {
				t.Fatalf("LockUploadExisting = %v, want a *NoStateDirError", err)
			}
			if want := filepath.Join(home, ".cargoship", "state"); missing.Dir != want {
				t.Errorf("NoStateDirError.Dir = %s, want %s", missing.Dir, want)
			}
			if after := treeOf3155(t, base); !slices.Equal(before, after) {
				t.Errorf("the dry run made something: before %q, after %q", before, after)
			}
			l, err = LockUpload(id)
			if err != nil {
				t.Fatalf("the delete can't take the lock the dry run said it would: %v", err)
			}
			_ = l.Release()
		})
	}
}
