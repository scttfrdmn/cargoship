package manifest

import "golang.org/x/sys/unix"

// faccessat2 is unix.Faccessat2, which a test makes answer ENOSYS, as a
// kernel before 5.8 does.
var faccessat2 = unix.Faccessat2

// statfs is unix.Statfs, which a test makes report a read-only mount, or
// fail.
var statfs = unix.Statfs

// canAccess is the check of mode on dir that a dry run asks for a restore
// (canWriteIn, canOpenFrom). faccessat2 with AT_EACCESS checks what mkdir
// and open do, for the process's effective IDs, ACLs and capabilities, so
// its EACCES is definite (the #2448 review, round 3, N1b). Where the kernel
// has no faccessat2 (before 5.8, as RHEL 8's and Amazon Linux 2's), or a
// seccomp filter refuses it, access(2) checks instead (N2): by the real IDs,
// so its EACCES isn't definite, but with the mount's flags, which x/sys's
// Faccessat leaves out there.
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
