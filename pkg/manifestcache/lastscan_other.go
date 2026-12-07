//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows)

package manifestcache

import (
	"fmt"
	"os"
)

// openRecord opens the record at path for reading. This platform has no
// O_NOFOLLOW the agent uses, so a symbolic link there is refused by a check
// of the path before the open, and the caller checks the open file is the
// one it named, and regular.
func openRecord(path string) (*os.File, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symbolic link, which isn't followed", path)
	}
	f, err := os.Open(path) // #nosec G304 -- a fixed name under the agent's own cache directory
	if err != nil {
		return nil, err
	}
	if ofi, err := f.Stat(); err != nil || !os.SameFile(fi, ofi) {
		_ = f.Close()
		return nil, fmt.Errorf("%s changed while it was opened", path)
	}
	return f, nil
}

// lockRecord takes no lock: this platform has no file lock the agent uses.
// The agent doesn't run here (the fleet baseline lock refuses), so nothing
// shares a record.
func lockRecord(string) (*os.File, error) { return nil, nil }

func unlockRecord(*os.File) error { return nil }
