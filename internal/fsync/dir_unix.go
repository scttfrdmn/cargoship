//go:build unix

package fsync

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// syncDir fsyncs dir. A filesystem that can't sync a directory has nothing
// more to flush, so that is no error (unsupported), nor is a directory it
// can't open, one it may write but not read (-wx), say: the sync is
// best-effort (#2960 review round 2).
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // dir is the caller's own state directory
	if err != nil {
		return nil
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil && !unsupported(err) {
		return fmt.Errorf("sync directory %s: %w", dir, err)
	}
	return nil
}

// unsupported reports whether err is a filesystem's answer that it can't
// sync, as some network and FUSE filesystems answer. On darwin EOPNOTSUPP
// (102) is not ENOTSUP (45), and SMB and FUSE mounts answer either, or ENOSYS.
func unsupported(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS)
}
