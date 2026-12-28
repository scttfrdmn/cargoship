//go:build unix

package fsync

import (
	"fmt"
	"os"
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
