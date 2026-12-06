//go:build linux

package pipeline

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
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
// numbers up, the inode number is left out (sourceIdentity).
func statIdentity(dir int, name string) (scanStat, error) {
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
		return fstatIdentity(dir, name, fsType, "")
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
		return fstatIdentity(dir, name, fsType, birth)
	}
	return scanStat{
		id:    sourceIdentity(unix.Mkdev(stx.Dev_major, stx.Dev_minor), stx.Ino, fsType, birth),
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

// smbInodes holds, by device, whether the SMB mount of that device numbers
// its inodes from the server's file IDs (smbServerInodes). It is read once
// per device, so the scan and the read of a file judge its identity alike.
var smbInodes sync.Map // uint64 → bool

// smbServerInodes reports whether the SMB mount of device dev numbers its
// inodes from the server's persistent file IDs (#1732 review round 5): its
// super options in /proc/self/mountinfo include serverino, the cifs default,
// which it drops by itself, and says so there, when the server gives none.
// With noserverino the client makes inode numbers up, and another for the
// same file once its inode leaves the cache. false when mountinfo can't be
// read, which leaves the inode number out.
func smbServerInodes(dev uint64) bool {
	if v, ok := smbInodes.Load(dev); ok {
		return v.(bool)
	}
	serverino := false
	if f, err := os.Open("/proc/self/mountinfo"); err == nil {
		serverino = cifsServerInodes(f, fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)))
		_ = f.Close()
	}
	v, _ := smbInodes.LoadOrStore(dev, serverino)
	return v.(bool)
}

// cifsServerInodes reports whether mountinfo, in /proc/self/mountinfo's
// format, has an SMB mount (cifs, smb3) of device majMin ("major:minor")
// whose super options include serverino.
func cifsServerInodes(mountinfo io.Reader, majMin string) bool {
	sc := bufio.NewScanner(mountinfo)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		// ID, parent ID, major:minor, root, mount point, options, optional
		// fields, "-", type, source, super options.
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 || fields[2] != majMin {
			continue
		}
		sep := slices.Index(fields[6:], "-")
		if sep < 0 || len(fields) < 6+sep+4 {
			continue
		}
		fsType, superOptions := fields[6+sep+1], fields[6+sep+3]
		if fsType != "cifs" && fsType != "smb3" {
			continue
		}
		return slices.Contains(strings.Split(superOptions, ","), "serverino")
	}
	return false
}
