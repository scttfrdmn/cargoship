//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package resume

import "golang.org/x/sys/unix"

// writable is nil when this user may make an entry in dir, and otherwise
// the error a Mkdir in it would give: EACCES, or EROFS on a file system
// mounted read-only (#3155 review, round 9). It asks access(2), which makes
// nothing.
func writable(dir string) error {
	return unix.Access(dir, unix.W_OK|unix.X_OK)
}
