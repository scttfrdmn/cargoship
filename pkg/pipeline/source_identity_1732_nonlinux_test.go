//go:build unix && !linux

package pipeline

import (
	"runtime"
	"testing"
)

// birthTimeRecorded1732 reports whether the identity carries a birth time
// here: on macOS and FreeBSD, whose stat gives st_birthtime.
func birthTimeRecorded1732(t *testing.T, _ string) bool {
	t.Helper()
	return runtime.GOOS == "darwin" || runtime.GOOS == "freebsd"
}
