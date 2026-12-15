//go:build windows

package sourcefs

import (
	"errors"

	"golang.org/x/sys/windows"
)

// mkfifo fails: Windows has no FIFOs in its file systems.
func mkfifo(string) error { return errors.New("no FIFOs on Windows") }

// closeHandle closes a Handle Reopen gave.
func closeHandle(h Handle) { _ = windows.CloseHandle(h) }
