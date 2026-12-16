package manifest

import "testing"

// mkdirCheckIsDefinite reports whether a dry run's check that a directory
// can be made in dir is mkdir's own (the #2448 review, round 3, N1b). On
// macOS it isn't: faccessat(2) asks W_OK of a directory as the right to add
// a file and a subdirectory, and mkdir needs only the second.
func mkdirCheckIsDefinite(t *testing.T, _ string) bool {
	t.Helper()
	return false
}
