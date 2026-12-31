package resume

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// unsearchableStateDir gives the test a home directory of its own whose
// state directory, ~/.cargoship/state, is there but this user can neither
// search nor write, as one a run under sudo made root's, 0700, is: a mode
// of 0 here, on a directory of this user's own, keeps out all but root. It
// returns the state directory. It skips on Windows, whose directories take
// their permissions from ACLs a mode doesn't set, and for root.
func unsearchableStateDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode keeps a directory from its owner only on Unix, and never from root")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".cargoship", "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	return dir
}

// TestLockUpload_AStateDirectoryItCantSearchIsUnwritable pins #3155 review,
// round 5, item 2: a state directory this user can't search gave the
// permission error of a lock file there that can't be opened
// (LockUnopenableError), naming a file to remove that may not be there,
// and a fresh run, which goes on without a state directory it can't write,
// was refused. It is ErrLockUnwritable now, naming the directory and how to
// fix it, from a dry run's look too.
func TestLockUpload_AStateDirectoryItCantSearchIsUnwritable(t *testing.T) {
	dir := unsearchableStateDir(t)
	const id = "20261231-00000000000000d5"
	l, err := LockUpload(id)
	if err == nil {
		_ = l.Release()
		t.Fatal("LockUpload took a lock in a directory it can't search")
	}
	probe := ProbeUpload(id)
	for _, got := range []error{err, probe} {
		var unopenable *LockUnopenableError
		if !errors.Is(got, ErrLockUnwritable) || errors.As(got, &unopenable) {
			t.Errorf("= %v, want ErrLockUnwritable: the directory can't be searched, whatever is in it", got)
			continue
		}
		msg := got.Error()
		if !strings.Contains(msg, dir) || !strings.Contains(msg, "chown") {
			t.Errorf("= %q, want it to name the directory %s, and how to give it back to this user", msg, dir)
		}
		if strings.Contains(msg, "rm ") || strings.Contains(msg, LockExtension) {
			t.Errorf("= %q, want no lock file named, to remove or not: it may not be there", msg)
		}
	}
}

// TestLockUpload_AStateDirectoryItCantWriteIsUnwritable: a state directory
// this user can search but not write, with no lock file in it, was
// ErrLockUnwritable already, naming the lock file it couldn't create. It
// names the directory, and how to fix it, now (#3155 review, round 5).
func TestLockUpload_AStateDirectoryItCantWriteIsUnwritable(t *testing.T) {
	dir := unsearchableStateDir(t)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	l, err := LockUpload("20261231-00000000000000d6")
	if err == nil {
		_ = l.Release()
		t.Fatal("LockUpload took a lock in a directory it can't write")
	}
	if !errors.Is(err, ErrLockUnwritable) {
		t.Fatalf("= %v, want ErrLockUnwritable", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "can't be searched or written") || !strings.Contains(msg, "chown") {
		t.Errorf("= %q, want it to say the directory %s can't be written, and how to fix it", msg, dir)
	}
}

// TestUploadLockedError_AHolderThatRecordsNoneYet pins #3155 review, round
// 5, item 1: a lock file that is held but records no holder is one a run is
// taking right now, which writes its record once it holds the lock, so the
// refusal says to run again in a moment.
func TestUploadLockedError_AHolderThatRecordsNoneYet(t *testing.T) {
	got := (&UploadLockedError{UploadID: "u1", Path: "/s/u1.lock"}).Error()
	if !strings.Contains(got, "taking the lock right now") || !strings.Contains(got, "run this again in a moment") {
		t.Errorf("Error() = %q, want it to say a run may be taking the lock right now, and to run again", got)
	}
}
