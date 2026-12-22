//go:build !linux

package manifest

import "testing"

// makeFolding makes dir ignore case, and reports whether it could: no
// filesystem here has a flag for one directory that a test can set, so it
// can't.
func makeFolding(*testing.T, string) bool { return false }
