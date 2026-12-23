//go:build linux

package migration

import (
	"fmt"
	"syscall"
)

// getInodeStat returns the inodes the filesystem a path is on reports, in
// all and free (statfs's f_files and f_ffree, #2743), and its inodeKind by
// its f_type (#2757 review, round 3), which entryLimits judges.
func getInodeStat(path string) (files, ffree uint64, kind inodeKind, err error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0, inodesUnknown, fmt.Errorf("failed to stat filesystem: %w", err)
	}
	// f_type is a 32-bit magic number in an integer of the architecture's
	// width and sign.
	return uint64(stat.Files), uint64(stat.Ffree), inodeKindOfMagic(uint32(stat.Type)), nil
}
