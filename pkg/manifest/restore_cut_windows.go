//go:build windows

package manifest

import (
	"errors"

	"golang.org/x/sys/windows"
)

// wsaReset is whether err holds WSAECONNRESET, the errno a connection reset
// gives on Windows, where syscall.ECONNRESET is no errno Windows returns
// (connReset).
func wsaReset(err error) bool {
	return errors.Is(err, windows.WSAECONNRESET)
}
