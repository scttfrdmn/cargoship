//go:build windows

package manifest

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// wsaReset2646 is the errno a connection reset gives on Windows, and
// whether a restore here takes it for a reset (connReset): it does.
func wsaReset2646() (syscall.Errno, bool) {
	return windows.WSAECONNRESET, true
}
