//go:build unix && !linux && !darwin

package migration

// getBlockSize returns the allocation unit of the filesystem a path is on
// where migrate trusts the filesystem's report of it: on the BSDs and the
// other Unix systems, none, so an extraction's files count in 4 KiB
// blocks, as v0.54.0 counted them (#2838 review, 1). macOS trusts only
// apfs, hfs, msdos and exfat (blockOfTypeName), and no BSD names a local
// filesystem so (FreeBSD's FAT is msdosfs, its exFAT a fusefs mount); an
// NFS, SMB or FUSE mount's f_bsize is what its server or daemon says.
func getBlockSize(string) (int64, error) {
	return 0, nil
}
