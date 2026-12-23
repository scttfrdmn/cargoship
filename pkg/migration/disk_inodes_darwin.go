//go:build darwin

package migration

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// getInodeStat returns the inodes the filesystem a path is on reports, in
// all and free (statfs's f_files and f_ffree, #2743), and its inodeKind by
// its f_fstypename (#2757 review, round 3), which entryLimits judges.
func getInodeStat(path string) (files, ffree uint64, kind inodeKind, err error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, 0, inodesUnknown, fmt.Errorf("failed to stat filesystem: %w", err)
	}
	return stat.Files, stat.Ffree, inodeKindOfName(unix.ByteSliceToString(stat.Fstypename[:])), nil
}
