//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package fleet

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// openLock opens the lock file at path, for reading and writing and created
// when missing (write), or for reading only. O_NOFOLLOW refuses a symbolic
// link at path (ELOOP) rather than opening what it names (review round 2 of
// #1614).
func openLock(path string, write bool) (*os.File, error) {
	flag := os.O_RDONLY
	if write {
		flag = os.O_RDWR | os.O_CREATE
	}
	return os.OpenFile(path, flag|unix.O_NOFOLLOW, 0o600) // #nosec G304 -- a fixed name under the agent's own state directory
}

// lockFile takes an exclusive flock on f without waiting. A flock belongs to
// the open file, so a second open of the same file, in this process or
// another, is refused it.
func lockFile(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) // #nosec G115 -- a file descriptor fits an int
	if errors.Is(err, unix.EWOULDBLOCK) {
		return errLockHeld
	}
	return err
}

func unlockFile(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_UN) // #nosec G115 -- a file descriptor fits an int
}
