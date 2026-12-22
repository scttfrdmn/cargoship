package migration

import "math"

// inodeBytes is the free bytes for each free inode at or below which a
// filesystem's count of inodes is taken to be made up, not a fixed table
// (fixedInodes): one free inode for each 512 bytes free, or more. A fixed
// table at its densest, mkfs.ext4's one for each KiB, reports half that.
const inodeBytes = 512

// fixedInodes returns the free inodes of a filesystem whose statfs reports
// files inodes in all, ffree of them free, and freeBytes bytes free (-1 when
// they couldn't be read), and whether that is a fixed number of them, which
// bounds the entries an extraction can make (#2743): ext4's table, made
// with the filesystem.
//
// #2757 review, round 2: btrfs reports no inodes (files 0). APFS, ZFS and XFS,
// which make inodes as they need them, report a count that grows with the
// free space: at least one free inode for each 512 bytes free (inodeBytes).
// ZFS reports one for each 512, XFS with 512-byte inodes about as many, and an
// APFS temp dir one for each 102.4. Taken as a table, that set an entry limit
// in the billions, and, as an entry limit is one, counted no block for an
// empty file: an archive of empty files extracted unbounded. Neither is
// fixed, so the byte limit bounds the entries, each counted a block
// (extraction.ExtractorConfig.BlockSize). Neither is a disk with no bytes
// free. With the free bytes unread, a count is taken as a table's.
func fixedInodes(files, ffree uint64, freeBytes int64) (free int64, fixed bool) {
	if files == 0 {
		return 0, false
	}
	// ffree*inodeBytes >= freeBytes, without the product overflowing.
	if freeBytes >= 0 && ffree >= (uint64(freeBytes)+inodeBytes-1)/inodeBytes {
		return 0, false
	}
	return int64(min(ffree, math.MaxInt64)), true
}

// freeBytesOrUnknown is free, the bytes free at a path, or -1 when reading
// them failed with err.
func freeBytesOrUnknown(free int64, err error) int64 {
	if err != nil {
		return -1
	}
	return free
}
