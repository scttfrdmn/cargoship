package manifest

import "golang.org/x/sys/unix"

// canMakeIn is the error os.Mkdir gives a directory made in dir, found
// without making one (#2146 review, I1): EACCES when dir can't be written
// to or searched, EROFS on a read-only volume, or nil. faccessat(2) with
// AT_EACCESS asks W_OK of a directory as the right to add a file and a
// subdirectory to it, and mkdir needs only the second, so its EACCES isn't
// definite: an ACL can grant only that (the #2448 review, round 2, R1).
func canMakeIn(dir string) (definite bool, err error) {
	return mkdirAccess(nil, func() error {
		return unix.Faccessat(unix.AT_FDCWD, dir, unix.W_OK|unix.X_OK, unix.AT_EACCESS)
	})
}
