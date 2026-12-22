package migration

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestFixedInodes pins the #2757 review, round 2. APFS, ZFS and XFS make
// inodes as they need them, but report a nonzero f_files, with an f_ffree
// that grows with the free space. migrate took any nonzero count as a fixed
// table, so its entry limit was in the billions there, the block each entry
// counts against the byte limit was off, and empty files were unbounded:
// macOS's own filesystem among them. A count of at least one free inode for
// each 512 bytes free isn't a fixed table's: ext4's densest is one per KiB.
// Neither is btrfs's, which reports none. The values are statfs's, as each
// filesystem reports them.
func TestFixedInodes(t *testing.T) {
	const gib = 1 << 30
	tests := []struct {
		name        string
		bsize       uint64
		bavail      uint64
		files       uint64
		ffree       uint64
		unknownFree bool
		fixed       bool
	}{
		// mkfs.ext4's default: an inode for each 16 KiB.
		{name: "ext4", bsize: 4096, bavail: 100 * gib / 4096, files: 200 * gib / (16 << 10), ffree: 100*gib/(16<<10) - 12, fixed: true},
		// mkfs.ext4 -i 1024, the densest table it makes.
		{name: "ext4 at its densest", bsize: 1024, bavail: 10 * gib / 1024, files: 20 * gib / 1024, ffree: 10*gib/1024 - 11, fixed: true},
		// XFS with 512-byte inodes: as many as its free blocks hold.
		{name: "xfs", bsize: 4096, bavail: 50 * gib / 4096, files: 50*gib/512 + 3000, ffree: 50*gib/512 + 64},
		// ZFS: one object for each 512 bytes available.
		{name: "zfs", bsize: 131072, bavail: 80 * gib / 131072, files: 80*gib/512 + 9000, ffree: 80 * gib / 512},
		// APFS, as an APFS temp dir on macOS reported it (statfs, #2757).
		{name: "apfs", bsize: 4096, bavail: 845057238, files: 33809875955, ffree: 33802289520},
		// btrfs reports no inodes at all.
		{name: "btrfs", bsize: 4096, bavail: 100 * gib / 4096},
		// A disk with no free bytes bounds nothing by its inodes.
		{name: "ext4, full", bsize: 4096, files: 6553600, ffree: 6000000},
		// With the free bytes unread, a count is taken as a table's.
		{name: "ext4, free bytes unread", files: 6553600, ffree: 6000000, unknownFree: true, fixed: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			free := int64(tc.bavail * tc.bsize)
			if tc.unknownFree {
				free = -1
			}
			n, fixed := fixedInodes(tc.files, tc.ffree, free)
			assert.Equal(t, tc.fixed, fixed, "%d free inodes, %d free bytes", tc.ffree, free)
			if fixed {
				assert.EqualValues(t, tc.ffree, n)
			} else {
				assert.Zero(t, n)
			}
		})
	}
}
