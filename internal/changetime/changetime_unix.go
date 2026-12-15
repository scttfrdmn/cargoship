//go:build !windows

package changetime

import "os"

// Stat is f.Stat: on Unix the stat carries the file's ctime, which Of gives.
func Stat(f *os.File) (os.FileInfo, error) { return f.Stat() }
