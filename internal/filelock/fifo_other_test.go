//go:build !unix

package filelock

import "errors"

// makeFIFO: this platform has no named pipe in the file system.
func makeFIFO(string) error { return errors.ErrUnsupported }
