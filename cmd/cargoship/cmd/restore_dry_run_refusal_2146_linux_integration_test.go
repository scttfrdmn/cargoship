//go:build integration && linux

package cmd

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

// mkdirCheckIsDefinite2146 reports whether a dry run's check that a
// directory can be made in dir is mkdir's own (the #2448 review, round 3,
// N1b): on Linux it is when the kernel has faccessat2, and a seccomp filter
// lets the process call it.
func mkdirCheckIsDefinite2146(t *testing.T, dir string) bool {
	t.Helper()
	err := unix.Faccessat2(unix.AT_FDCWD, dir, unix.W_OK|unix.X_OK, unix.AT_EACCESS)
	return !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EPERM)
}
