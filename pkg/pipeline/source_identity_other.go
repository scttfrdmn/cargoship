//go:build unix && !linux

package pipeline

// statIdentity is what the scan records of name in the directory dir is open
// on, not following a link, or of the file dir is open on when name is ""
// (scanStat). The identity is the device and inode number, with no birth
// time (#1732 review round 4). macOS and FreeBSD keep one, st_birthtime, but
// a call can change it: setting a file's modification time before its birth
// time moves the birth time back too, on APFS and on UFS2 (FreeBSD's
// utimes(2), since 2002), so a `touch -t` backdating a file in place between
// the scan and the read failed the run. APFS doesn't reuse a freed inode
// number; elsewhere a file given the inode number of one removed since the
// scan isn't told from it.
func statIdentity(dir int, name string) (scanStat, error) {
	return fstatIdentity(dir, name, 0, "")
}

// smbServerInodes is false: only Linux's SMB client is told by its f_type
// (sourceIdentity), which fstatIdentity isn't given here.
func smbServerInodes(uint64) bool { return false }
