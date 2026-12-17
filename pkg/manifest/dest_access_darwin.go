package manifest

import "golang.org/x/sys/unix"

// canAccess is the check of mode on dir that a dry run asks for a restore
// (canWriteIn, canOpenFrom). faccessat(2) with AT_EACCESS asks W_OK of a
// directory as the right to add a file and a subdirectory to it, and mkdir
// needs only the second, so its EACCES isn't definite: an ACL can grant only
// that (the #2448 review, round 2, R1).
func canAccess(dir string, mode uint32) (definite bool, err error) {
	return mkdirAccess(nil, func() error {
		return unix.Faccessat(unix.AT_FDCWD, dir, mode, unix.AT_EACCESS)
	})
}

// readOnlyMount reports whether statfs finds dir on a read-only volume
// (MNT_RDONLY).
func readOnlyMount(dir string) bool {
	var st unix.Statfs_t
	return unix.Statfs(dir, &st) == nil && st.Flags&unix.MNT_RDONLY != 0
}
