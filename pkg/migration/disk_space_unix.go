//go:build unix

package migration

import (
	"fmt"
	"math"
	"syscall"
)

// getAvailableDiskSpace returns the available disk space for a path on Unix systems
func getAvailableDiskSpace(path string) (int64, error) {
	var stat syscall.Statfs_t
	err := syscall.Statfs(path, &stat)
	if err != nil {
		return 0, fmt.Errorf("failed to stat filesystem: %w", err)
	}

	// Available blocks * block size
	available := int64(stat.Bavail) * int64(stat.Bsize)
	return available, nil
}

// getFreeInodes returns the free inodes of the filesystem a path is on, and
// whether it has a fixed number of them: btrfs, which makes them as it
// needs them, reports none at all (#2743).
func getFreeInodes(path string) (int64, bool, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, false, fmt.Errorf("failed to stat filesystem: %w", err)
	}
	if stat.Files == 0 {
		return 0, false, nil
	}
	return int64(min(uint64(stat.Ffree), math.MaxInt64)), true, nil
}
