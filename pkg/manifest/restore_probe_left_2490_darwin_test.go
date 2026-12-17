package manifest

import "testing"

// noRemoval2490 is a directory for TestProbes_NameWhatTheyCouldntRemove's
// row in which a file or directory can be made and none removed, and the
// reason a remove there fails: on macOS, a new one whose ACL denies it
// (noRemoval2459).
func noRemoval2490(t *testing.T, _ string) (dir, reason string) {
	t.Helper()
	return noRemoval2459(t), "permission denied"
}
