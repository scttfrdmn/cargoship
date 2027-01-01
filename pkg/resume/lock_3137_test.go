package resume

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// lockFileOf is upload id's lock file, as LockUpload names it.
func lockFileOf(t *testing.T, id string) string {
	t.Helper()
	dir, err := GetStateDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, id+LockExtension)
}

// TestLockUpload_RefusesASecondRun pins #3137's local lock: nothing stopped a
// second run of an upload under this state directory while one ran, and the two stored
// at the same keys. The second is refused, naming the process that holds the
// lock, and what to do. Another upload has a lock of its own, and once the
// lock is released its file is gone and the next run takes it.
func TestLockUpload_RefusesASecondRun(t *testing.T) {
	const id = "20261230-0123456789abcdef"
	held, err := LockUpload(id)
	if err != nil {
		t.Fatalf("LockUpload: %v", err)
	}
	defer func() { _ = held.Release() }()

	_, err = LockUpload(id)
	var locked *UploadLockedError
	if !errors.As(err, &locked) {
		t.Fatalf("second LockUpload = %v, want an *UploadLockedError", err)
	}
	if locked.UploadID != id || locked.PID != os.Getpid() || locked.Path != lockFileOf(t, id) || locked.Started.IsZero() {
		t.Errorf("locked = %+v, want upload %s, pid %d and path %s", locked, id, os.Getpid(), lockFileOf(t, id))
	}
	// #3210: the lock is a file in the state directory, so it keeps out only
	// the runs under it, those with this home directory; the refusal names it.
	for _, want := range []string{
		"upload " + id + " is already running under this state directory (" + filepath.Dir(lockFileOf(t, id)) + "): ",
		fmt.Sprintf("another process (pid %d", os.Getpid()),
		"holds its lock, " + lockFileOf(t, id),
		"A run that crashed holds no lock",
		fmt.Sprintf("if no process %d is running", os.Getpid()),
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q doesn't say %q", err, want)
		}
	}

	other, err := LockUpload("20261230-fedcba9876543210")
	if err != nil {
		t.Fatalf("LockUpload of another upload: %v, want its own lock", err)
	}
	_ = other.Release()

	if err := held.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, err := os.Lstat(lockFileOf(t, id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lock file after Release: %v, want it removed", err)
	}
	if err := held.Release(); err != nil {
		t.Errorf("a second Release = %v, want nothing to do", err)
	}
	again, err := LockUpload(id)
	if err != nil {
		t.Fatalf("LockUpload after Release: %v", err)
	}
	_ = again.Release()
}

// TestLockUpload_TakesTheLockFileACrashedRunLeft pins #3137's rule that a
// run that crashed can't wedge the runs after it: its lock file is left,
// recording it, but the system released its lock as it exited, so the next
// run takes it. (internal/filelock's TestTryLock_AKilledHolderLeavesNoLock
// kills a real holder.)
func TestLockUpload_TakesTheLockFileACrashedRunLeft(t *testing.T) {
	const id = "20261230-00000000000000aa"
	dir, err := GetStateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	left := "host=crashed pid=99999 started=2026-12-01T00:00:00Z\n"
	if err := os.WriteFile(lockFileOf(t, id), []byte(left), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := LockUpload(id)
	if err != nil {
		t.Fatalf("LockUpload over a crashed run's lock file = %v, want it taken", err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
}

// TestLockUpload_RefusesAnInvalidID: an ID that would place the lock file
// outside the state directory is refused, as statePath refuses it (#921).
func TestLockUpload_RefusesAnInvalidID(t *testing.T) {
	if _, err := LockUpload("../x"); !errors.Is(err, ErrInvalidUploadID) {
		t.Errorf("LockUpload(../x) = %v, want ErrInvalidUploadID", err)
	}
}

// TestLockUpload_UnwritableStateDir: a state directory that can't be
// written gives ErrLockUnwritable, for the pipeline to tell from a held lock.
func TestLockUpload_UnwritableStateDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a read-only mode doesn't stop file creation on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can write whatever the mode")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Chmod(home, 0o500); err != nil { // #nosec G302 -- the test needs a directory it can't write
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) }) // #nosec G302 -- restores the test's own directory
	if _, err := LockUpload("20261230-00000000000000bb"); !errors.Is(err, ErrLockUnwritable) {
		t.Errorf("LockUpload under a read-only home = %v, want ErrLockUnwritable", err)
	}
}

// TestLockUpload_NoHomeDirectory pins #3155's review, finding 3: with no
// home directory to find (HOME unset, as for a systemd system service, or
// USERPROFILE on Windows), GetStateDir fails, and LockUpload returned its
// error bare, which the pipeline doesn't take for ErrLockUnwritable, so a
// fresh run that saves no state there either was refused. It wraps
// ErrLockUnwritable now.
func TestLockUpload_NoHomeDirectory(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("home", "") // plan9
	l, err := LockUpload("20261230-00000000000000cc")
	if err == nil {
		_ = l.Release()
		t.Fatal("LockUpload with no home directory took a lock")
	}
	if !errors.Is(err, ErrLockUnwritable) {
		t.Errorf("LockUpload with no home directory = %v, want ErrLockUnwritable", err)
	}
}

// TestUploadLockedError_UnknownHolder: a lock file that names no process
// still gives a refusal, without a pid.
func TestUploadLockedError_UnknownHolder(t *testing.T) {
	e := &UploadLockedError{UploadID: "u1", Path: "/s/u1.lock"}
	got := e.Error()
	if strings.Contains(got, "pid") || !strings.Contains(got, "another process holds its lock, /s/u1.lock") ||
		!strings.Contains(got, "if no run of it is going") {
		t.Errorf("Error() = %q", got)
	}
}

// TestLockFiles_AreNoStates: ListStates and ListStateSummaries list the
// state files, not the lock files beside them.
func TestLockFiles_AreNoStates(t *testing.T) {
	home := t.TempDir() // a state directory of its own, so no other test's state is listed
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const id = "20261230-00000000000000cc"
	l, err := LockUpload(id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Release() }()
	states, skipped, err := ListStates()
	if err != nil || len(states) != 0 || len(skipped) != 0 {
		t.Errorf("ListStates = %v, %v, %v; want nothing", states, skipped, err)
	}
	sums, skipped, err := ListStateSummaries()
	if err != nil || len(sums) != 0 || len(skipped) != 0 {
		t.Errorf("ListStateSummaries = %v, %v, %v; want nothing", sums, skipped, err)
	}
}
