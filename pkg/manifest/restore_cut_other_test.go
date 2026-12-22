//go:build !windows

package manifest

import "syscall"

// wsaReset2646 is the errno a connection reset gives on Windows,
// WSAECONNRESET, and whether a restore here takes it for a reset
// (connReset): it doesn't, off Windows, where the number is no reset's.
func wsaReset2646() (syscall.Errno, bool) {
	return syscall.Errno(10054), false
}
