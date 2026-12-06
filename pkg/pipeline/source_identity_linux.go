//go:build linux

package pipeline

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// statIdentity is the identity of name in the directory dir is open on, not
// following a link, or of the file dir is open on when name is "", and its
// type. The identity is the device and inode number and, where the file
// system records one, the birth time (#1732 review round 3): a file system
// reuses a freed inode number for another file, which has another birth
// time. statx gives it. Without statx (a kernel before 4.11, or a sandbox
// that refuses it) fstatat gives the rest, with no birth time.
func statIdentity(dir int, name string) (string, os.FileMode, error) {
	flags := unix.AT_SYMLINK_NOFOLLOW
	if name == "" {
		flags |= unix.AT_EMPTY_PATH
	}
	var stx unix.Statx_t
	err := ignoringEINTR(func() error {
		return unix.Statx(dir, name, flags, unix.STATX_TYPE|unix.STATX_INO|unix.STATX_BTIME, &stx)
	})
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return fstatIdentity(dir, name, func(*unix.Stat_t) string { return "" })
	}
	if err != nil {
		return "", 0, err
	}
	id := fmt.Sprintf("%d:%d", unix.Mkdev(stx.Dev_major, stx.Dev_minor), stx.Ino)
	if stx.Mask&unix.STATX_BTIME != 0 {
		id += fmt.Sprintf("@%d.%09d", stx.Btime.Sec, stx.Btime.Nsec)
	}
	return id, modeType(uint32(stx.Mode)), nil
}
