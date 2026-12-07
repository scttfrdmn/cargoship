// Package noatime opens source files for reading without updating their
// access times, where the operating system allows it (#1516).
//
// --auto-tier picks each file's storage class from its access time. On most
// systems a read updates that time: Linux under relatime (the default) or
// strictatime, macOS when the access time is older than the modification time,
// and an mmap on either. CargoShip's own reads would then make a later upload of
// the same tree, or a resume, see every file it read as just accessed. Linux
// has an open flag for this, O_NOATIME, which it grants to the file's owner and
// to a process with CAP_FOWNER (root, for one). Where the flag is refused, and
// on systems without one (macOS, Windows), a file is opened as os.Open opens it,
// and reading it can update its access time.
package noatime

import (
	"errors"
	"os"
	"syscall"
)

// Open opens name for reading, as os.Open does, asking the operating system
// not to update the file's access time when it is read (see the package doc).
func Open(name string) (*os.File, error) {
	return open(flag, func(flag int) (*os.File, error) {
		return os.OpenFile(name, os.O_RDONLY|flag, 0) //nolint:gosec // G304: the caller's path, opened read-only
	})
}

// OpenInRoot opens name in root for reading, as root.Open does, asking the
// operating system not to update the file's access time when it is read.
func OpenInRoot(root *os.Root, name string) (*os.File, error) {
	return open(flag, func(flag int) (*os.File, error) {
		return root.OpenFile(name, os.O_RDONLY|flag, 0)
	})
}

// OpenWith opens a file with openFlags, the caller's own open, passing it the
// platform's no-access-time flag to add to its open flags, and calls it again
// with 0 when the operating system refuses that flag, as Open does. It is for
// an open Open and OpenInRoot don't make, such as an openat relative to a
// directory (#1711). openFlags must return the open's error as it is, so a
// refused flag (EPERM) can be told from any other error.
func OpenWith(openFlags func(flag int) (*os.File, error)) (*os.File, error) {
	return open(flag, openFlags)
}

// open opens with noAtime, the platform's no-access-time flag, and opens
// again without it when the operating system refuses the flag: Linux returns
// EPERM for O_NOATIME on a file the process neither owns nor has CAP_FOWNER
// for. Any other error is the open's own.
func open(noAtime int, openFlags func(flag int) (*os.File, error)) (*os.File, error) {
	if noAtime == 0 {
		return openFlags(0)
	}
	f, err := openFlags(noAtime)
	if err != nil && errors.Is(err, syscall.EPERM) {
		return openFlags(0)
	}
	return f, err
}
