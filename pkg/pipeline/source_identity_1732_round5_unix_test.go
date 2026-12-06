//go:build unix

package pipeline

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// TestSourceIdentity_UsesTheBirthTimeOnlyWhereItIsReliable pins the #1732
// security review's round 5. The birth time was part of the identity on any
// Linux file system that gave one, and two of them give one that changes for
// the same file:
//   - overlayfs: a touch, append or chmod of a file in a lower layer copies it
//     up into a new inode on the upper layer, with a new birth time, while
//     the device and inode number overlayfs reports stay (the reviewer's
//     alpine:3 container, f_type 0x794c7630). The run failed with "it isn't
//     the file the scan found";
//   - SMB: NTFS tunneling copies a removed file's creation time onto a new one
//     given its name, and Samba derives one from the oldest of the file's
//     times, so the birth time tells nothing apart there.
//
// The birth time only defends against a freed inode number reused for
// another file between the scan and the read, so it is kept only on the file
// systems where it is set once, at creation: ext2/3/4, xfs, btrfs and tmpfs.
// Everywhere else (and where fstatfs failed, 0) the identity is the device
// and inode. On SMB, the inode number is kept when the mount numbers inodes
// from the server's file IDs (serverino, the default), and left out when it
// makes them up (noserverino); this device is no SMB mount, so it is left out.
// (Round 6: the mounts are this run's, read from an empty mountinfo.)
func TestSourceIdentity_UsesTheBirthTimeOnlyWhereItIsReliable(t *testing.T) {
	const dev, ino, birth = uint64(0xFFFF_FFFF), uint64(12), "@5.000000006"
	m := mounts1732("", io.Discard)
	for _, tc := range []struct {
		name   string
		fsType int64
		want   string
	}{
		{"ext2/3/4", 0xEF53, "4294967295:12@5.000000006"},
		{"xfs", 0x58465342, "4294967295:12@5.000000006"},
		{"btrfs", 0x9123683E, "4294967295:12@5.000000006"},
		{"tmpfs", 0x01021994, "4294967295:12@5.000000006"},
		{"overlayfs", 0x794C7630, "4294967295:12"},
		{"nfs", 0x6969, "4294967295:12"},
		{"fuse", 0x65735546, "4294967295:12"},
		{"zfs", 0x2FC12FC1, "4294967295:12"},
		{"f2fs", 0xF2F52010, "4294967295:12"},
		{"fstatfs failed, or not Linux", 0, "4294967295:12"},
		{"cifs, made-up inode numbers", 0xFF534D42, "4294967295:-"},
		{"smb2", 0xFE534D42, "4294967295:-"},
		{"the old smbfs", 0x517B, "4294967295:-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, m.sourceIdentity(dev, ino, tc.fsType, birth), "f_type %#x", tc.fsType)
		})
	}
	// Where the inode number is left out, another one is the same file.
	assert.Equal(t, m.sourceIdentity(dev, 12, 0xFF534D42, birth), m.sourceIdentity(dev, 99, 0xFF534D42, "@7.000000008"))
}

// TestScan_SkipsAFileReplacedAfterWalksLstat pins the scanner's skip (#1732
// review round 5, nit 3) of a file that Walk's lstat, by path, found regular
// but that the stat in the directory the scan holds open finds is something
// else. b is swapped for a link to outside/ once the walk has opened it, so
// Walk lists outside/ and lstats outside/x, a regular file, through the link;
// the scan's own stat reads x in the b it opened, now b.real, where x is a
// link or a FIFO. It is skipped as what it is there, and not emitted.
func TestScan_SkipsAFileReplacedAfterWalksLstat(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(t *testing.T, path string)
		said string
	}{
		{"by a link", func(t *testing.T, path string) {
			require.NoError(t, os.Symlink(filepath.Join("..", "a.txt"), path))
		}, "symbolic link (not followed)"},
		{"by a FIFO", func(t *testing.T, path string) {
			require.NoError(t, unix.Mkfifo(path, 0o600))
		}, "not a regular file (p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, outside := t.TempDir(), t.TempDir()
			write1732(t, filepath.Join(src, "a.txt"), "cargoship-test 1732 kept\n")
			require.NoError(t, os.MkdirAll(filepath.Join(src, "b"), 0o750))
			tc.make(t, filepath.Join(src, "b", "x"))
			write1732(t, filepath.Join(outside, "x"), secretContent1711)

			swapped := false
			found, said := scanSaid1732(t, src, func(path string) {
				if !swapped && path == filepath.Join(src, "b") {
					swapped = true
					require.NoError(t, os.Rename(filepath.Join(src, "b"), filepath.Join(src, "b.real")))
					require.NoError(t, os.Symlink(outside, filepath.Join(src, "b")))
				}
			})
			require.True(t, swapped, "the walk visits b")
			assert.Contains(t, found, "a.txt")
			assert.NotContains(t, found, "b/x", "a file the scan's own stat finds isn't regular is not emitted")
			assert.Contains(t, said, filepath.Join(src, "b", "x")+`": `+tc.said, "and is skipped as what it is: %s", said)
		})
	}
}

// scanSaid1732 is scan1732, with what the scan said on stderr.
func scanSaid1732(t *testing.T, src string, visited func(path string)) (map[string]chunking.File, string) {
	t.Helper()
	found := map[string]chunking.File{}
	said := captureStderr(t, func() {
		output := make(chan *Job, 10)
		s, err := NewScannerStage(&ScannerConfig{RootPath: src, Workers: 1}, output, nil)
		require.NoError(t, err)
		s.visited = visited
		require.NoError(t, s.Start(context.Background()))
		for job := range output {
			for _, f := range job.Chunk.Files {
				rel, err := filepath.Rel(src, filepath.FromSlash(f.Path))
				require.NoError(t, err)
				found[filepath.ToSlash(rel)] = f
			}
		}
		require.NoError(t, s.Stop())
	})
	return found, said
}
