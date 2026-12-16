//go:build unix && !linux

package sourcefs

// pathMax is PATH_MAX, 1024 on darwin and the BSDs: a path this long or
// longer is one the kernel reads none of by path (ENAMETOOLONG), counting
// its terminating NUL.
const pathMax = 1024
