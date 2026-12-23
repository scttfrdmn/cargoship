//go:build unix

package migration

import (
	"fmt"
	"syscall"
)

// getAvailableDiskSpace returns the available disk space for a path on Unix
// systems, or errNoSize where the filesystem reports none (freeBytes).
func getAvailableDiskSpace(path string) (int64, error) {
	var stat syscall.Statfs_t
	err := syscall.Statfs(path, &stat)
	if err != nil {
		return 0, fmt.Errorf("failed to stat filesystem: %w", err)
	}
	return freeBytes(path, uint64(stat.Blocks), int64(stat.Bavail), int64(stat.Bsize))
}

// freeBytes is the free space statfs reports of the filesystem at path,
// bavail blocks of bsize bytes, or errNoSize where it reports no blocks at
// all (#2800 review). It is 0 or less where the filesystem is full:
// FreeBSD's bavail is negative once root has used its reserve.
func freeBytes(path string, blocks uint64, bavail, bsize int64) (int64, error) {
	if blocks == 0 {
		return 0, fmt.Errorf("%s: %w (statfs reports 0 blocks)", path, errNoSize)
	}
	return bavail * bsize, nil
}
