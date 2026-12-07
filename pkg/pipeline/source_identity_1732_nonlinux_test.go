//go:build unix && !linux

package pipeline

import "testing"

// birthTimeRecorded1732 reports whether the identity carries a birth time
// here: it doesn't outside Linux (#1732 review round 4), since macOS's and
// FreeBSD's st_birthtime can be moved back by setting the modification time.
func birthTimeRecorded1732(t *testing.T, _ string) bool {
	t.Helper()
	return false
}
