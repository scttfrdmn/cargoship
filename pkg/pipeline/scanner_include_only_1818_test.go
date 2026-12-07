package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScanner_AnIncludeOnlyWalkOfALinkIsntNothingToUpload pins #1818 review
// round 3's second decision. The #1239 check fails a scan that skipped
// entries and found no regular file, saying the tree "holds no regular
// files". A walk of IncludeOnlyFiles (an incremental's change set) sees only
// the set, so a link in it made the check fail a tree that holds regular
// files, as this one does. The check is a full walk's now. A full walk of a
// tree of links only still fails it (TestScanner_SymlinkOnlyTreeHasNothingToUpload).
func TestScanner_AnIncludeOnlyWalkOfALinkIsntNothingToUpload(t *testing.T) {
	skipWithoutSymlinks(t)
	root := symlinkTree(t, 1, 1)
	var got []string
	var scanErr error
	var s *ScannerStage
	stderr := captureStderr(t, func() {
		got, scanErr = scanTree(t, &ScannerConfig{RootPath: root, Workers: 1, IncludeOnlyFiles: []string{"l0.txt"}}, &s)
	})
	assert.Empty(t, got)
	require.NoError(t, scanErr, "the tree holds a regular file the walk of the change set didn't look at")
	assert.Equal(t, int64(1), s.SkippedSymlinks(), "the link is still skipped, and counted")
	assert.Contains(t, stderr, "l0.txt\": symbolic link (not followed)")
}
