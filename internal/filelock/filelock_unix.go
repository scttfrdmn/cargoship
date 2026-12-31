//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// removeHeld: an open file can be removed here, so Remove removes the lock
// file while it still holds the lock.
const removeHeld = true

// openLock opens the lock file at path, for reading and writing and created
// when missing (write), or for reading only. O_NOFOLLOW refuses a symbolic
// link at path (ELOOP) rather than opening what it names (review round 2 of
// #1614). The read-only open doesn't wait (O_NONBLOCK): a named pipe put at
// path after openLockFile looked made it wait for a writer, and the agent
// hung (#1719 follow-up). What it opens is checked after.
func openLock(path string, write bool) (*os.File, error) {
	flag := os.O_RDONLY | unix.O_NONBLOCK
	if write {
		flag = os.O_RDWR | os.O_CREATE
	}
	return os.OpenFile(path, flag|unix.O_NOFOLLOW, 0o600) // #nosec G304 -- a lock file under the caller's own state directory
}

// linkCount is the number of names (hard links) of the open file f.
func linkCount(f *os.File) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil { // #nosec G115 -- a file descriptor fits an int
		return 0, err
	}
	return uint64(st.Nlink), nil
}

// lockFile takes an exclusive flock on f without waiting. A flock belongs to
// the open file, so a second open of the same file, in this process or
// another, is refused it.
func lockFile(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) // #nosec G115 -- a file descriptor fits an int
	if errors.Is(err, unix.EWOULDBLOCK) {
		return errHeld
	}
	return err
}

// sharedLockHeld reports whether another open file holds the exclusive lock
// on f: whether a shared flock of it, taken without waiting, is refused. One
// that is taken is released at once.
func sharedLockHeld(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB) // #nosec G115 -- a file descriptor fits an int
	switch {
	case errors.Is(err, unix.EWOULDBLOCK):
		return true, nil
	case err != nil:
		return false, err
	}
	return false, unlockFile(f)
}

func unlockFile(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_UN) // #nosec G115 -- a file descriptor fits an int
}
