//go:build unix

package manifest

import "golang.org/x/sys/unix"

// canMakeIn is the error os.Mkdir gives a directory made in dir, as access(2)
// finds it without making one (#2146 review, I1): EACCES when dir can't be
// written to or searched, EROFS on a read-only volume, or nil.
func canMakeIn(dir string) error {
	return unix.Access(dir, unix.W_OK|unix.X_OK)
}
