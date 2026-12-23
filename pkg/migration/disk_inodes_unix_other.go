//go:build unix && !linux && !darwin

package migration

import (
	"fmt"
	"syscall"
)

// getInodeStat returns the inodes the filesystem a path is on reports, in
// all and free (statfs's f_files and f_ffree, #2743). Its type isn't read
// here, so entryLimits bounds it both ways (#2757 review, round 3).
func getInodeStat(path string) (files, ffree uint64, kind inodeKind, err error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0, inodesUnknown, fmt.Errorf("failed to stat filesystem: %w", err)
	}
	return uint64(stat.Files), uint64(stat.Ffree), inodesUnknown, nil
}
