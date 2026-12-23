package migration

import "math"

// inodeKind is what migrate knows of the inodes of the filesystem its
// extraction writes to, by the type statfs reports (#2757 review, round 3).
type inodeKind int

const (
	// inodesUnknown is a filesystem of a type migrate doesn't know.
	inodesUnknown inodeKind = iota
	// inodesFixed is a filesystem whose inodes are a table made with it:
	// ext2, ext3 and ext4.
	inodesFixed
	// inodesDynamic is a filesystem that makes inodes as it needs them: XFS,
	// btrfs, ZFS, APFS, HFS+ and NTFS.
	inodesDynamic
)

// Linux statfs f_type magic numbers (linux/magic.h, and ZFS's own).
const (
	ext4Magic  = 0xEF53 // ext2, ext3 and ext4 alike
	xfsMagic   = 0x58465342
	btrfsMagic = 0x9123683E
	zfsMagic   = 0x2FC12FC1
)

// inodeKindOfMagic is the inodeKind of a Linux filesystem whose statfs
// reports the f_type magic.
func inodeKindOfMagic(magic uint32) inodeKind {
	switch magic {
	case ext4Magic:
		return inodesFixed
	case xfsMagic, btrfsMagic, zfsMagic:
		return inodesDynamic
	}
	return inodesUnknown
}

// inodeKindOfName is the inodeKind of a filesystem whose statfs reports the
// type name, f_fstypename, as macOS's does.
func inodeKindOfName(name string) inodeKind {
	switch name {
	case "apfs", "hfs", "zfs":
		return inodesDynamic
	}
	return inodesUnknown
}

// entryLimits returns how migrate bounds the entries an extraction creates
// on a filesystem of kind whose statfs reports files inodes in all, ffree of
// them free (#2743): the free inodes its entry limit is taken from, and
// limited, whether it has one, and whether every entry counts at least a
// block against its byte limit too (extraction.ExtractorConfig.EntryBlocks).
//
// #2757 review, round 3: by the type, not by the counts. Round 2 took a
// count of fewer than one free inode for each 512 bytes free as a fixed
// table, but XFS caps f_files at maxicount, imaxpct (25% by default) of
// the disk in inodes: a mostly empty 1 TB XFS reports about 488M free
// against about 2G for each 512 bytes free. Taken as a table, its entry
// limit was set, and an empty file counted no block, so an archive of about
// 900 GB of data and hundreds of millions of empty files passed both
// limits, and their inode chunks, about 225 GB, filled the disk.
//
//   - A fixed table, ext4's, bounds the entries by its free inodes, and an
//     empty file takes no block.
//   - A filesystem that makes inodes as it needs them (XFS, btrfs, ZFS,
//     APFS, HFS+, NTFS) has no entry limit: every entry counts a block, so
//     the byte limit bounds the entries.
//   - One of a type migrate doesn't know is bounded both ways: by its free
//     inodes, where it reports any, and with every entry counting a block.
//     #2757 review, round 6: one that reports a count and none free is taken
//     to report none, as a fixed table with none free is refused before the
//     extraction (extractArchive): many FUSE, network and overlay mounts
//     report that and still create files.
func entryLimits(kind inodeKind, files, ffree uint64) (inodes int64, limited, entryBlocks bool) {
	if kind == inodesDynamic || files == 0 || kind != inodesFixed && ffree == 0 {
		return 0, false, true
	}
	return int64(min(ffree, math.MaxInt64)), true, kind != inodesFixed
}
