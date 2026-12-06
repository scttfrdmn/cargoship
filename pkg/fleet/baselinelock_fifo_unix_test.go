//go:build unix

package fleet

import "golang.org/x/sys/unix"

// makeFIFO makes a named pipe at path.
func makeFIFO(path string) error { return unix.Mkfifo(path, 0o600) }
