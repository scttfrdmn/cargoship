//go:build linux

package pipeline

import (
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// statx and fstatfs are unix.Statx and unix.Fstatfs, which tests replace
// (#1732 review round 5).
var (
	statx   = unix.Statx
	fstatfs = unix.Fstatfs
)

// statIdentity is what the scan records of name in the directory dir is open
// on, not following a link, or of the file dir is open on when name is ""
// (scanStat). The identity is the device and inode number and, where the
// file system sets it once, the birth time (#1732 review round 3): a file
// system reuses a freed inode number for another file, which has another
// birth time. statx gives it, and on the file systems sourceIdentity keeps it
// for no call changes it, unlike a birth time on macOS or FreeBSD (round 4).
// Without statx (a kernel before 4.11, or a sandbox that refuses it) fstatat
// gives the rest, with no birth time. On an SMB mount that makes its inode
// numbers up, the inode number is left out (smbMounts.sourceIdentity, by m,
// the run's mounts).
func statIdentity(dir int, name string, m *smbMounts) (scanStat, error) {
	flags := unix.AT_SYMLINK_NOFOLLOW
	if name == "" {
		flags |= unix.AT_EMPTY_PATH
	}
	fsType := fileSystemType(dir)
	var stx unix.Statx_t
	err := ignoringEINTR(func() error {
		return statx(dir, name, flags, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &stx)
	})
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return fstatIdentity(dir, name, fsType, "", m)
	}
	if err != nil {
		return scanStat{}, err
	}
	birth := ""
	if stx.Mask&unix.STATX_BTIME != 0 {
		birth = fmt.Sprintf("@%d.%09d", stx.Btime.Sec, stx.Btime.Nsec)
	}
	// A file system that leaves out a field statx was asked for (its
	// timestamp would read as 1970, which tiers a file as old): fstatat's.
	const want = unix.STATX_TYPE | unix.STATX_INO | unix.STATX_SIZE | unix.STATX_ATIME | unix.STATX_MTIME | unix.STATX_CTIME
	if stx.Mask&want != want {
		return fstatIdentity(dir, name, fsType, birth, m)
	}
	return scanStat{
		id:    m.sourceIdentity(unix.Mkdev(stx.Dev_major, stx.Dev_minor), stx.Ino, fsType, birth),
		mode:  modeType(uint32(stx.Mode)),
		size:  int64(stx.Size), //nolint:gosec // G115: a file's size fits an int64
		atime: statxTime(stx.Atime),
		mtime: statxTime(stx.Mtime),
		ctime: statxTime(stx.Ctime),
	}, nil
}

// statxTime is ts as a time.
func statxTime(ts unix.StatxTimestamp) time.Time { return time.Unix(ts.Sec, int64(ts.Nsec)) }

// fileSystemType is statfs's f_type for the file system fd is on, or 0 if
// fstatfs fails, which leaves the identity its device and inode number.
func fileSystemType(fd int) int64 {
	var sf unix.Statfs_t
	if err := ignoringEINTR(func() error { return fstatfs(fd, &sf) }); err != nil {
		return 0
	}
	return int64(sf.Type) //nolint:unconvert // int32 or uint32 on some architectures
}
