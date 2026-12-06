//go:build linux

package pipeline

import (
	"testing"

	"golang.org/x/sys/unix"
)

// birthTimeRecorded1732 reports whether the identity of path carries a birth
// time: the file system records one statx gives, and is one whose birth time
// the identity uses (#1732 review round 5: ext2/3/4, xfs, btrfs and tmpfs,
// not, say, a container's overlayfs).
func birthTimeRecorded1732(t *testing.T, path string) bool {
	t.Helper()
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME, &stx); err != nil {
		t.Logf("statx: %v", err)
		return false
	}
	var sf unix.Statfs_t
	if err := unix.Statfs(path, &sf); err != nil {
		t.Logf("statfs: %v", err)
		return false
	}
	switch uint32(sf.Type) { //nolint:gosec // G115: f_type magics are 32 bits
	case 0xEF53, 0x58465342, 0x9123683E, 0x01021994:
		return stx.Mask&unix.STATX_BTIME != 0
	}
	return false
}
