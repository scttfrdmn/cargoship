package manifest

import (
	"errors"

	"golang.org/x/sys/unix"
)

// faccessat2 is unix.Faccessat2, which a test makes answer ENOSYS, as a
// kernel before 5.8 does.
var faccessat2 = unix.Faccessat2

// statfs is unix.Statfs, which a test makes report a read-only mount, or
// fail.
var statfs = unix.Statfs

// canMakeIn is the error os.Mkdir gives a directory made in dir, found
// without making one (#2146 review, I1): EACCES when dir can't be written
// to or searched, EROFS on a read-only volume, or nil. faccessat2 with
// AT_EACCESS checks what mkdir does, for the process's effective IDs, ACLs
// and capabilities, so its EACCES is definite (the #2448 review, round 3,
// N1b). Where the kernel has no faccessat2 (before 5.8, as RHEL 8's and
// Amazon Linux 2's), or a seccomp filter refuses it, access(2) checks
// instead (N2): by the real IDs, so its EACCES isn't definite, but with
// the mount's flags, which x/sys's Faccessat leaves out there.
//
// Both check dir's permissions before a mount's read-only flag, and mkdir
// checks the flag first, once it has looked in dir. So on a read-only mount
// over a writable filesystem (a :ro bind mount or volume), they answer
// EACCES for a user who can search dir but not write to it, where mkdir
// answers EROFS (#2476). An EACCES for a dir that statfs finds on a
// read-only mount, and that can be searched, is taken for mkdir's EROFS.
func canMakeIn(dir string) (definite bool, err error) {
	definite, err = canAccess(dir, unix.W_OK|unix.X_OK)
	if errors.Is(err, unix.EACCES) && readOnlyMount(dir) {
		if _, searchErr := canAccess(dir, unix.X_OK); searchErr == nil {
			return true, unix.EROFS
		}
	}
	return definite, err
}

// canAccess is canMakeIn's check of mode on dir: faccessat2's, or
// access(2)'s where there is none (mkdirAccess).
func canAccess(dir string, mode uint32) (definite bool, err error) {
	return mkdirAccess(func() error {
		return faccessat2(unix.AT_FDCWD, dir, mode, unix.AT_EACCESS)
	}, func() error {
		return unix.Access(dir, mode)
	})
}

// readOnlyMount reports whether statfs finds dir on a read-only mount:
// ST_RDONLY, which Linux sets for the mount's own read-only flag and its
// filesystem's.
func readOnlyMount(dir string) bool {
	var st unix.Statfs_t
	return statfs(dir, &st) == nil && st.Flags&unix.ST_RDONLY != 0
}
