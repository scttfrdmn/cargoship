//go:build linux || darwin

package manifest

import (
	"errors"
	"syscall"
)

// mkdirAccess is canMakeIn's answer from check, a check of dir that is
// mkdir's own, and fallback, one that may be stricter than mkdir's (the
// #2448 review, round 3). check is nil where there is none. One that the
// kernel doesn't have, or that a seccomp filter refuses, answers ENOSYS or
// EPERM, and fallback answers instead. definite reports whether an EACCES
// is mkdir's own: the restore refuses it whatever. Any other error is, as
// EROFS on a read-only volume.
func mkdirAccess(check, fallback func() error) (definite bool, err error) {
	if check != nil {
		if err := check(); !errors.Is(err, syscall.ENOSYS) && !errors.Is(err, syscall.EPERM) {
			return true, err
		}
	}
	return false, fallback()
}
