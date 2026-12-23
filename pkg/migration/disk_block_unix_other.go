//go:build unix && !linux && !darwin

package migration

import (
	"fmt"
	"syscall"
)

// getBlockSize returns the allocation unit of the filesystem a path is on:
// statfs's f_bsize, the fundamental block size on the BSDs (#2761).
func getBlockSize(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("failed to stat filesystem: %w", err)
	}
	return int64(stat.Bsize), nil
}
