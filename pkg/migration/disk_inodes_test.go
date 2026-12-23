package migration

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestEntryLimits pins the #2757 review, rounds 2 and 3. APFS, ZFS and XFS
// make inodes as they need them, but report a nonzero f_files. migrate took
// any nonzero count as a fixed table, so its entry limit was in the
// billions there, the block each entry counts against the byte limit was
// off, and empty files were unbounded: macOS's own filesystem among them.
// Round 2 judged a table by the counts: fewer than one free inode for each
// 512 bytes free. But XFS caps f_files at maxicount, imaxpct (25% by
// default) of the disk in inodes, below that on a mostly empty disk, so it
// was taken as a table again. Round 3 judges by the filesystem's type:
// ext4's table bounds the entries, a filesystem that makes inodes as it
// needs them has no entry limit and counts every entry a block, and one of
// a type migrate doesn't know is bounded both ways. The values are statfs's,
// as each filesystem reports them.
func TestEntryLimits(t *testing.T) {
	const gib, tb = 1 << 30, 1000 * 1000 * 1000 * 1000
	tests := []struct {
		name         string
		kind         inodeKind
		files, ffree uint64
		limited      bool // an entry limit, of ffree
		entryBlocks  bool
	}{
		// mkfs.ext4's default: an inode for each 16 KiB.
		{name: "ext4", kind: inodesFixed, files: 200 * gib / (16 << 10), ffree: 100*gib/(16<<10) - 12, limited: true},
		// mkfs.ext4 -i 1024, the densest table it makes.
		{name: "ext4 at its densest", kind: inodesFixed, files: 20 * gib / 1024, ffree: 10*gib/1024 - 11, limited: true},
		// A full table still bounds the entries.
		{name: "ext4 with no inode free", kind: inodesFixed, files: 6553600, limited: true},
		// XFS on a mostly empty 1 TB disk, its f_files capped at maxicount.
		{name: "xfs, its inodes capped", kind: inodesDynamic, files: tb / 4 / 512, ffree: tb/4/512 - 64, entryBlocks: true},
		// XFS with 512-byte inodes: as many as its free blocks hold.
		{name: "xfs", kind: inodesDynamic, files: 50*gib/512 + 3000, ffree: 50*gib/512 + 64, entryBlocks: true},
		// ZFS: one object for each 512 bytes available.
		{name: "zfs", kind: inodesDynamic, files: 80*gib/512 + 9000, ffree: 80 * gib / 512, entryBlocks: true},
		// APFS, as an APFS temp dir on macOS reported it (statfs, #2757).
		{name: "apfs", kind: inodesDynamic, files: 33809875955, ffree: 33802289520, entryBlocks: true},
		// btrfs reports no inodes at all.
		{name: "btrfs", kind: inodesDynamic, entryBlocks: true},
		// A type migrate doesn't know, with a count: bounded both ways.
		{name: "an unknown type", files: 6553600, ffree: 6000000, limited: true, entryBlocks: true},
		// One with no count is bounded by its bytes, each entry a block.
		{name: "an unknown type with no count", entryBlocks: true},
		// #2757 review, round 6: many FUSE, network and overlay mounts
		// report a count and none free, and still create files: no count.
		{name: "an unknown type with no inode free", files: 1000000, entryBlocks: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n, limited, entryBlocks := entryLimits(tc.kind, tc.files, tc.ffree)
			assert.Equal(t, tc.limited, limited, "an entry limit")
			assert.Equal(t, tc.entryBlocks, entryBlocks, "every entry counted a block")
			if limited {
				assert.EqualValues(t, tc.ffree, n)
			} else {
				assert.Zero(t, n)
			}
		})
	}
}

// TestInodeKinds pins which types migrate knows (#2757 review, round 3):
// Linux's by statfs's f_type, macOS's by its f_fstypename.
func TestInodeKinds(t *testing.T) {
	for magic, want := range map[uint32]inodeKind{
		0xEF53: inodesFixed, 0x58465342: inodesDynamic, 0x9123683E: inodesDynamic, 0x2FC12FC1: inodesDynamic,
		0x01021994: inodesUnknown, 0x6969: inodesUnknown, 0: inodesUnknown, // tmpfs, NFS
	} {
		assert.Equal(t, want, inodeKindOfMagic(magic), "f_type %#x", magic)
	}
	for name, want := range map[string]inodeKind{
		"apfs": inodesDynamic, "hfs": inodesDynamic, "zfs": inodesDynamic, "msdos": inodesUnknown, "exfat": inodesUnknown,
		"nfs": inodesUnknown, "": inodesUnknown,
	} {
		assert.Equal(t, want, inodeKindOfName(name), "f_fstypename %q", name)
	}
}
