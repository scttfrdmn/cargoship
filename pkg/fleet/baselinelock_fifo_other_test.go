//go:build !unix

package fleet

import "errors"

// makeFIFO: this platform has no named pipe in the file system.
func makeFIFO(string) error { return errors.ErrUnsupported }
