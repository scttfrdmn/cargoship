//go:build linux

package sourcefs

import "golang.org/x/sys/unix"

// pathMax is PATH_MAX: a path this long or longer is one the kernel reads
// none of by path (ENAMETOOLONG), counting its terminating NUL.
const pathMax = unix.PathMax
