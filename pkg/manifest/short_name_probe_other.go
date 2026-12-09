//go:build !windows

package manifest

import "os"

// makesShortNames reports whether the volume under destDir, which root
// holds, gives a file it creates an 8.3 short name (#2071): false, as only a
// restore on Windows looks for them.
func makesShortNames(_ *os.Root, _ string) bool {
	return false
}
