//go:build unix

package migration

import (
	"fmt"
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

// getInodeStat returns the inodes the filesystem a path is on reports, in
// all and free: statfs's f_files and f_ffree (#2743), which fixedInodes
// judges.
func getInodeStat(path string) (files, ffree uint64, err error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0, fmt.Errorf("failed to stat filesystem: %w", err)
	}
	return uint64(stat.Files), uint64(stat.Ffree), nil
}
