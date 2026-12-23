package migration

import "math"

// Linux statfs f_type magic numbers (linux/magic.h, and ntfs3's own) of the
// local filesystems whose allocation unit statfs reports as f_frsize, with
// ext4Magic, xfsMagic and btrfsMagic (#2761).
const (
	msdosMagic = 0x4D44     // FAT: msdos and vfat alike
	exfatMagic = 0x2011BAB0 // exfat
	ntfsMagic  = 0x5346544E // ntfs, the driver before ntfs3
	ntfs3Magic = 0x7366746E // ntfs3
	f2fsMagic  = 0xF2F52010 // f2fs
	tmpfsMagic = 0x01021994 // tmpfs
)

// blockOfMagic is the allocation unit migrate takes from a Linux statfs of
// a filesystem of type magic that reports frsize as f_frsize: frsize, for a
// local filesystem of a type migrate knows reports its unit there, and 0,
// none, for any other (#2761). FAT, exFAT and ntfs3 report their cluster,
// up to 128 KiB on an external drive and more; ext4, XFS, btrfs and f2fs
// their block; tmpfs its page. Over NFS, f_frsize and f_bsize are the
// transfer size, often 1 MiB, and CIFS/SMB and FUSE mounts report what
// their server or daemon says, so a 1-byte file would count that much:
// migrate trusts none of them. ext4 with bigalloc reports its block, not
// its cluster, as no statfs field holds the cluster.
func blockOfMagic(magic uint32, frsize int64) int64 {
	switch magic {
	case ext4Magic, xfsMagic, btrfsMagic, msdosMagic, exfatMagic, ntfsMagic, ntfs3Magic, f2fsMagic, tmpfsMagic:
		return frsize
	}
	return 0
}

// blockOfTypeName is the allocation unit migrate takes from a macOS statfs
// of a filesystem of type name (f_fstypename) that reports bsize as
// f_bsize: bsize, for a local filesystem of a type migrate knows reports
// its unit there, apfs, hfs, msdos and exfat, and 0, none, for any other
// (#2838 review, 1). An smbfs, nfs, webdav or macFUSE mount reports what
// its server or daemon says, as on Linux (blockOfMagic): a 1 MiB unit
// counted each small file a MiB, and refused an archive v0.54.0 migrated.
func blockOfTypeName(name string, bsize int64) int64 {
	switch name {
	case "apfs", "hfs", "msdos", "exfat":
		return bsize
	}
	return 0
}

// driveRemote is GetDriveType's DRIVE_REMOTE, a network drive.
const driveRemote = 4

// trustedDrive reports whether migrate takes a Windows volume's cluster, of
// a drive GetDriveType reports driveType of, for its allocation unit: not
// for a remote one, a mapped SMB share's, whose cluster is what its server
// says (#2838 review, 1).
func trustedDrive(driveType uint32) bool {
	return driveType != driveRemote
}

// clusterSize is the cluster of a Windows volume whose GetDiskFreeSpace
// reports sectorsPerCluster sectors of bytesPerSector bytes in each (#2761),
// at most math.MaxInt64.
func clusterSize(sectorsPerCluster, bytesPerSector uint32) int64 {
	return int64(min(uint64(sectorsPerCluster)*uint64(bytesPerSector), math.MaxInt64))
}

// extractBlockOf is the block migrate counts an extraction's files in on a
// filesystem whose allocation unit is unit, 0 when it isn't known: unit, and
// at least extractBlock (#2761). Counted in extractBlock alone, a 1-byte
// file on an exFAT drive with 128 KiB clusters took 32 times what was
// counted, so the disk filled before the limit tripped.
func extractBlockOf(unit int64) int64 {
	return max(extractBlock, unit)
}
