//go:build linux

package pipeline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestCIFSServerInodes pins how the #1732 review's round 5 tells an SMB
// mount that numbers its inodes from the server's file IDs (serverino, the
// cifs default) from one that makes them up (noserverino), by the super
// options of the device's line in /proc/self/mountinfo.
func TestCIFSServerInodes(t *testing.T) {
	const mountinfo = `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw,serverino
36 22 0:52 / /mnt/share rw,relatime shared:7 master:2 - cifs //nas/share rw,vers=3.1.1,cache=strict,username=u,uid=0,noforget,gid=0,addr=10.0.0.2,soft,nounix,serverino,mapposix,rsize=4194304,wsize=4194304,bsize=1048576,echo_interval=60,actimeo=1,closetimeo=1
37 22 0:53 / /mnt/other rw,relatime - cifs //nas/other rw,vers=3.1.1,noserverino,mapposix
38 22 0:54 / /mnt/smb3 rw - smb3 //nas/x rw,serverino
39 22 0:55 /a\040b /mnt/sp\040ace rw - cifs //nas/s rw,serverino
40 22 0:56 / /mnt/fuse rw - fuse.sshfs u@h:/ rw,user_id=0,serverino
`
	for _, tc := range []struct {
		majMin string
		want   bool
	}{
		{"0:52", true},  // cifs, serverino
		{"0:53", false}, // noserverino
		{"0:54", true},  // smb3
		{"0:55", true},  // escaped spaces in the paths
		{"8:1", false},  // not SMB
		{"0:56", false}, // not SMB
		{"0:99", false}, // not mounted
	} {
		got, err := cifsServerInodes(strings.NewReader(mountinfo), tc.majMin)
		assert.NoError(t, err)
		assert.Equal(t, tc.want, got, tc.majMin)
	}
}

// TestStatIdentity_ReadsTheFileSystemType pins the wiring of fstatfs's
// f_type into the identity (#1732 review round 5, nit 3): the birth time is
// kept on ext4, and left out on overlayfs.
func TestStatIdentity_ReadsTheFileSystemType(t *testing.T) {
	dir := t.TempDir()
	write1732(t, filepath.Join(dir, "x.txt"), "cargoship-test 1732 typed\n")
	var stx unix.Statx_t
	require.NoError(t, unix.Statx(unix.AT_FDCWD, filepath.Join(dir, "x.txt"), unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME, &stx))
	if stx.Mask&unix.STATX_BTIME == 0 {
		t.Skip("the file system records no birth time")
	}
	for _, tc := range []struct {
		name  string
		set   func(buf *unix.Statfs_t) // f_type is int32, uint32 or int64 by architecture
		birth bool
	}{
		{"ext4", func(buf *unix.Statfs_t) { buf.Type = 0xEF53 }, true},
		{"overlayfs", func(buf *unix.Statfs_t) { buf.Type = 0x794C7630 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			real := fstatfs
			t.Cleanup(func() { fstatfs = real })
			fstatfs = func(fd int, buf *unix.Statfs_t) error {
				if err := real(fd, buf); err != nil {
					return err
				}
				tc.set(buf)
				return nil
			}
			st := statIdentity1732(t, dir, "x.txt")
			assert.Equal(t, tc.birth, strings.Contains(st.id, "@"), "identity %s", st.id)
		})
	}
}

// TestStatIdentity_AStatxMissingAFieldFallsBackToFstat pins the fallback of
// #1732's round 4 (nit 3 of round 5): a file system whose statx leaves out a
// field it was asked for (here the access time, which tiers a file) has the
// stat's fields taken from fstatat instead, not a 1970 time.
func TestStatIdentity_AStatxMissingAFieldFallsBackToFstat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.txt")
	write1732(t, path, "cargoship-test 1732 partial\n")
	when := time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, when, when))
	want := statIdentity1732(t, dir, "x.txt")

	real := statx
	t.Cleanup(func() { statx = real })
	statx = func(dirfd int, name string, flags, mask int, stx *unix.Statx_t) error {
		if err := real(dirfd, name, flags, mask, stx); err != nil {
			return err
		}
		stx.Mask &^= unix.STATX_ATIME
		stx.Atime = unix.StatxTimestamp{}
		return nil
	}
	got := statIdentity1732(t, dir, "x.txt")
	assert.True(t, got.atime.Equal(when), "the access time is fstatat's, not %s", got.atime)
	assert.Equal(t, want.id, got.id, "and the identity is the same")
	assert.Equal(t, want.size, got.size)
}

// statIdentity1732 is statIdentity of name in dir.
func statIdentity1732(t *testing.T, dir, name string) scanStat {
	t.Helper()
	d, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	defer func() { _ = unix.Close(d) }()
	st, err := statIdentity(d, name, newSMBMounts())
	require.NoError(t, err)
	return st
}
