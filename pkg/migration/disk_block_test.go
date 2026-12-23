package migration

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBlockOfMagic_TrustsTheUnitOfALocalFilesystemOnly pins #2761. migrate
// counted an extraction's files in 4 KiB blocks everywhere, so on an exFAT
// or FAT drive with 128 KiB clusters, or NTFS with 64 KiB, a 1-byte file
// took 16 to 32 times what it counted, and the disk filled before the limit
// tripped. A Linux statfs's f_frsize is the unit of a local filesystem of a
// type migrate knows reports it there, and is taken; over NFS, CIFS/SMB or
// FUSE it is what a server or daemon says, often a 1 MiB transfer size, and
// isn't.
func TestBlockOfMagic_TrustsTheUnitOfALocalFilesystemOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		magic  uint32
		frsize int64
		want   int64
	}{
		{name: "exFAT with 128 KiB clusters", magic: exfatMagic, frsize: 128 << 10, want: 128 << 10},
		{name: "FAT with 32 KiB clusters", magic: msdosMagic, frsize: 32 << 10, want: 32 << 10},
		{name: "ntfs3 with 64 KiB clusters", magic: ntfs3Magic, frsize: 64 << 10, want: 64 << 10},
		{name: "ntfs", magic: ntfsMagic, frsize: 4 << 10, want: 4 << 10},
		{name: "ext4", magic: ext4Magic, frsize: 4 << 10, want: 4 << 10},
		{name: "XFS with 64 KiB blocks", magic: xfsMagic, frsize: 64 << 10, want: 64 << 10},
		{name: "btrfs with 16 KiB sectors", magic: btrfsMagic, frsize: 16 << 10, want: 16 << 10},
		{name: "f2fs", magic: f2fsMagic, frsize: 4 << 10, want: 4 << 10},
		{name: "tmpfs with 64 KiB pages", magic: tmpfsMagic, frsize: 64 << 10, want: 64 << 10},
		{name: "NFS's transfer size", magic: 0x6969, frsize: 1 << 20},
		{name: "CIFS", magic: 0xFF534D42, frsize: 1 << 20},
		{name: "SMB2", magic: 0xFE534D42, frsize: 1 << 20},
		{name: "FUSE (fuseblk)", magic: 0x65735546, frsize: 128 << 10},
		{name: "ZFS's record size", magic: zfsMagic, frsize: 128 << 10},
		{name: "a type migrate doesn't know", magic: 0x12345678, frsize: 64 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, blockOfMagic(tc.magic, tc.frsize))
		})
	}
}

// TestExtractBlockOf_CountsAtLeast4KiB pins #2761: an extraction's files
// count in the filesystem's unit, and in 4 KiB at least, as one migrate
// doesn't trust, or can't read, reports none.
func TestExtractBlockOf_CountsAtLeast4KiB(t *testing.T) {
	for _, tc := range []struct{ unit, want int64 }{
		{unit: 0, want: 4 << 10},
		{unit: -1, want: 4 << 10},
		{unit: 512, want: 4 << 10},
		{unit: 4 << 10, want: 4 << 10},
		{unit: 64 << 10, want: 64 << 10},
		{unit: 128 << 10, want: 128 << 10},
		{unit: 32 << 20, want: 32 << 20},
	} {
		assert.Equal(t, tc.want, extractBlockOf(tc.unit), "unit %d", tc.unit)
	}
}

// TestClusterSize_IsSectorsPerClusterTimesBytesPerSector pins #2761's
// reading of a Windows volume's cluster, from what GetDiskFreeSpace reports.
func TestClusterSize_IsSectorsPerClusterTimesBytesPerSector(t *testing.T) {
	assert.Equal(t, int64(4<<10), clusterSize(8, 512))
	assert.Equal(t, int64(64<<10), clusterSize(128, 512))
	assert.Equal(t, int64(128<<10), clusterSize(32, 4096))
	assert.Equal(t, int64(32<<20), clusterSize(1<<16, 512), "exFAT's largest")
	assert.Equal(t, int64(math.MaxInt64), clusterSize(1<<32-1, 1<<32-1), "no overflow")
}

// TestBlockOfTypeName_TrustsTheUnitOfALocalMacFilesystemOnly pins the
// #2838 review, 1. macOS took f_bsize from any mount, so an smbfs, NFS,
// webdav or macFUSE mount reporting a 1 MiB unit counted each small file a
// MiB, and refused an archive v0.54.0 migrated. migrate takes it of apfs,
// hfs, msdos and exfat alone now, by f_fstypename, and counts 4 KiB blocks
// on any other.
func TestBlockOfTypeName_TrustsTheUnitOfALocalMacFilesystemOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		unit int64
		want int64
	}{
		{"apfs", 4 << 10, 4 << 10},
		{"hfs", 4 << 10, 4 << 10},
		{"msdos", 32 << 10, 32 << 10},
		{"exfat", 128 << 10, 128 << 10},
		{"smbfs", 1 << 20, 0},
		{"nfs", 1 << 20, 0},
		{"webdav", 1 << 20, 0},
		{"macfuse", 1 << 20, 0},
		{"osxfuse", 1 << 20, 0},
		{"APFS", 4 << 10, 0},
		{"", 4 << 10, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, blockOfTypeName(tc.name, tc.unit))
			assert.Equal(t, max(tc.want, 4<<10), extractBlockOf(blockOfTypeName(tc.name, tc.unit)))
		})
	}
}

// TestTrustedDrive_TrustsNoRemoteDrive pins the #2838 review, 1, on
// Windows: a mapped SMB share's cluster is what its server says, so a
// remote drive's (DRIVE_REMOTE) counts 4 KiB blocks, and a fixed or
// removable one's, an exFAT USB drive's among them, its cluster.
func TestTrustedDrive_TrustsNoRemoteDrive(t *testing.T) {
	for _, tc := range []struct {
		name      string
		driveType uint32
		want      bool
	}{
		{"DRIVE_REMOVABLE", 2, true},
		{"DRIVE_FIXED", 3, true},
		{"DRIVE_REMOTE", 4, false},
		{"DRIVE_CDROM", 5, true},
		{"DRIVE_RAMDISK", 6, true},
	} {
		assert.Equal(t, tc.want, trustedDrive(tc.driveType), tc.name)
	}
}

// TestGetBlockSize_ReadsTheTempDirsUnit reads the allocation unit of a temp
// dir on this machine, read-only, as migrate takes it (#2761), and logs it:
// statfs on Linux and macOS, GetVolumePathName, GetDriveType and
// GetDiskFreeSpace on Windows, and none on the BSDs. A unit migrate doesn't
// trust is 0, and counts as 4 KiB.
func TestGetBlockSize_ReadsTheTempDirsUnit(t *testing.T) {
	dir := t.TempDir()
	unit, err := getBlockSize(dir)
	require.NoError(t, err)
	t.Logf("%s: unit %d, counted in %d-byte blocks", dir, unit, extractBlockOf(unit))
	assert.GreaterOrEqual(t, unit, int64(0))
	assert.GreaterOrEqual(t, extractBlockOf(unit), int64(extractBlock))
}
