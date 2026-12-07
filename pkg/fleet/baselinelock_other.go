//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows)

package fleet

import (
	"fmt"
	"os"
	"runtime"
)

// openLock opens the lock file at path, for reading and writing and created
// when missing (write), or for reading only. Lock refuses on this platform
// whatever is opened (lockFile), and what is opened must be a regular file.
func openLock(path string, write bool) (*os.File, error) {
	flag := os.O_RDONLY
	if write {
		flag = os.O_RDWR | os.O_CREATE
	}
	return os.OpenFile(path, flag, 0o600) // #nosec G304 -- a fixed name under the agent's own state directory
}

// lockFile refuses: this platform has no file lock the agent uses, and an
// agent that can't lock its writer's baseline doesn't run (#1614).
func lockFile(*os.File) error {
	return fmt.Errorf("locking a file isn't supported on %s", runtime.GOOS)
}

func unlockFile(*os.File) error { return nil }

// linkCount is 1: this platform has no link count the agent reads, and Lock
// refuses on it anyway (lockFile).
func linkCount(*os.File) (uint64, error) { return 1, nil }
