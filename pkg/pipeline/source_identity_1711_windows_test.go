//go:build windows

package pipeline

import "errors"

// mkfifo1711 fails: Windows has no FIFOs in the file system.
func mkfifo1711(string) error { return errors.New("no FIFOs on Windows") }
