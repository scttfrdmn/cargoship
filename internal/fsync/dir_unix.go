//go:build unix

package fsync

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// syncDir fsyncs dir. A filesystem that can't sync a directory (EINVAL or
// ENOTSUP, as some network and FUSE filesystems answer) has nothing more to
// flush, so that is no error.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // dir is the caller's own state directory
	if err != nil {
		return fmt.Errorf("open directory %s to sync it: %w", dir, err)
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return fmt.Errorf("sync directory %s: %w", dir, err)
	}
	return nil
}
