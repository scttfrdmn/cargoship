//go:build linux

package noatime

import "syscall"

// flag asks the kernel not to update the access time of the file read.
const flag = syscall.O_NOATIME
