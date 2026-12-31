//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows)

package filelock

import (
	"fmt"
	"os"
	"runtime"
)

// removeHeld: TryLock never holds a lock here.
const removeHeld = false

// openLock opens the lock file at path, for reading and writing and created
// when missing (write), or for reading only. TryLock refuses on this platform
// whatever is opened (lockFile), and what is opened must be a regular file.
func openLock(path string, write bool) (*os.File, error) {
	flag := os.O_RDONLY
	if write {
		flag = os.O_RDWR | os.O_CREATE
	}
	return os.OpenFile(path, flag, 0o600) // #nosec G304 -- a lock file under the caller's own state directory
}

// lockFile refuses: this platform has no file lock TryLock uses, and a
// caller that can't take its lock doesn't run (#1614, #3137).
func lockFile(*os.File) error {
	return fmt.Errorf("locking a file isn't supported on %s", runtime.GOOS)
}

// sharedLockHeld refuses, as lockFile does: this platform has no file lock
// to look at.
func sharedLockHeld(*os.File) (bool, error) {
	return false, fmt.Errorf("locking a file isn't supported on %s", runtime.GOOS)
}

func unlockFile(*os.File) error { return nil }

// linkCount is 1: this platform has no link count TryLock reads, and it
// refuses on it anyway (lockFile).
func linkCount(*os.File) (uint64, error) { return 1, nil }
