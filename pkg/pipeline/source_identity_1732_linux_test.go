//go:build linux

package pipeline

import (
	"testing"

	"golang.org/x/sys/unix"
)

// birthTimeRecorded1732 reports whether the file system path is on records
// a birth time statx gives.
func birthTimeRecorded1732(t *testing.T, path string) bool {
	t.Helper()
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME, &stx); err != nil {
		t.Logf("statx: %v", err)
		return false
	}
	return stx.Mask&unix.STATX_BTIME != 0
}
