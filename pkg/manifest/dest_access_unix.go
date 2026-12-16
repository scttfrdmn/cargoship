//go:build linux || darwin

package manifest

import "golang.org/x/sys/unix"

// canMakeIn is the error os.Mkdir gives a directory made in dir, as
// faccessat(2) finds it, for the process's effective IDs and privileges,
// without making one (#2146 review, I1): EACCES when dir can't be written
// to or searched, EROFS on a read-only volume, or nil. access(2) asks for
// the right to add a file to dir too, which mkdir doesn't, so its EACCES
// is only a likely refusal (destDirRefusal). Where Linux has no
// faccessat2 (before 5.8, or a seccomp filter refuses it), x/sys checks the
// mode bits alone for AT_EACCESS, which leaves out ACLs.
func canMakeIn(dir string) error {
	return unix.Faccessat(unix.AT_FDCWD, dir, unix.W_OK|unix.X_OK, unix.AT_EACCESS)
}
