package manifest

import "golang.org/x/sys/unix"

// faccessat2 is unix.Faccessat2, which a test makes answer ENOSYS, as a
// kernel before 5.8 does.
var faccessat2 = unix.Faccessat2

// canMakeIn is the error os.Mkdir gives a directory made in dir, found
// without making one (#2146 review, I1): EACCES when dir can't be written
// to or searched, EROFS on a read-only volume, or nil. faccessat2 with
// AT_EACCESS checks what mkdir does, for the process's effective IDs, ACLs
// and capabilities, so its EACCES is definite (the #2448 review, round 3,
// N1b). Where the kernel has no faccessat2 (before 5.8, as RHEL 8's and
// Amazon Linux 2's), or a seccomp filter refuses it, access(2) checks
// instead (N2): by the real IDs, so its EACCES isn't definite, but with
// the mount's flags, which x/sys's Faccessat leaves out there.
func canMakeIn(dir string) (definite bool, err error) {
	return mkdirAccess(func() error {
		return faccessat2(unix.AT_FDCWD, dir, unix.W_OK|unix.X_OK, unix.AT_EACCESS)
	}, func() error {
		return unix.Access(dir, unix.W_OK|unix.X_OK)
	})
}
