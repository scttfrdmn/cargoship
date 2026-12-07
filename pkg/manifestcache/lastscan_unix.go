//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package manifestcache

import (
	"os"

	"golang.org/x/sys/unix"
)

// openRecord opens the record at path for reading without following a
// symbolic link there (O_NOFOLLOW: ELOOP), and without blocking on a named
// pipe (O_NONBLOCK, which a regular file ignores). The caller checks the
// open file is regular (#1639 round 4): a check of the path before the open
// could be raced.
func openRecord(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) // #nosec G304 -- a fixed name under the agent's own cache directory
}

// lockRecord takes an exclusive lock on the lock file at path, created when
// missing, and waits for it. O_NOFOLLOW refuses a symbolic link there. The
// lock is the same flock the fleet baseline lock takes, held only around a
// record's read and write, and it belongs to the open file, so a second
// open, in this process or another, waits for it.
func lockRecord(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600) // #nosec G304 -- a fixed name under the agent's own cache directory
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX) // #nosec G115 -- a file descriptor fits an int
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// unlockRecord releases the lock lockRecord took, and closes its file.
func unlockRecord(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_UN) // #nosec G115 -- a file descriptor fits an int
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
