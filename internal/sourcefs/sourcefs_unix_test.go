//go:build unix

package sourcefs

import "golang.org/x/sys/unix"

// mkfifo makes a FIFO at path.
func mkfifo(path string) error { return unix.Mkfifo(path, 0o600) }

// closeHandle closes a Handle Reopen gave.
func closeHandle(h Handle) { _ = unix.Close(h) }
