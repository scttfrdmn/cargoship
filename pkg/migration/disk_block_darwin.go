//go:build darwin

package migration

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// getBlockSize returns the allocation unit of the filesystem a path is on:
// statfs's f_bsize, the fundamental block size on macOS (#2761).
func getBlockSize(path string) (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("failed to stat filesystem: %w", err)
	}
	return int64(stat.Bsize), nil
}
