package manifest

import (
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRelativeToSource_ComparesCleanPaths pins #1782: a root recorded relative
// or unclean holds the files the walk gave under its cleaned form, and a root
// that is already clean relates its paths as before.
func TestRelativeToSource_ComparesCleanPaths(t *testing.T) {
	for _, tc := range []struct {
		root, entry, want string
	}{
		// Recorded relative or unclean, as a ghostship cycle wrote it.
		{"./src", "src/a.txt", "a.txt"},
		{"./src", "src/sub/b.txt", "sub/b.txt"},
		{"/srv/./data", "/srv/data/a.txt", "a.txt"},
		{"/srv//data/", "/srv/data/sub/b.txt", "sub/b.txt"},
		{"/srv/x/../data", "/srv/data/a.txt", "a.txt"},
		{"./a.txt", "./a.txt", "a.txt"}, // a root that is the file, as the walk passes it
		// Clean, as before.
		{"src/", "src/a.txt", "a.txt"},
		{"/abs/src", "/abs/src/a.txt", "a.txt"},
		{"/abs/src", "/abs/src", "src"},
		{"../src", "../src/a.txt", "a.txt"},
		{"/", "/a.txt", "a.txt"},
		{".", "a.txt", "a.txt"},
		{"", "/abs/src/a.txt", "/abs/src/a.txt"},
		// A path under the root as recorded relates exactly as it did, dot
		// segments and all (restore's sanitizer handles those).
		{"/s", "/s/./x/../y.txt", "./x/../y.txt"},
		// Not under the root: unchanged, and "/a/bc" isn't under "/a/b" (#624).
		{"/a/b", "/a/bc/x", "/a/bc/x"},
		{"./src", "other/a.txt", "other/a.txt"},
		{"/srv/./data", "/srv/database/a.txt", "/srv/database/a.txt"},
	} {
		assert.Equal(t, tc.want, RelativeToSource(tc.root, tc.entry), "%q under %q", tc.entry, tc.root)
	}
}

// TestRelativeToSource_AnUncleanUNCRootMatchesOnlyCleaned pins #1803's
// review round 2 (N1): a UNC root a Windows agent recorded unclean holds
// files whose path is unclean too, since cleaning a UNC path in slash form
// takes one of its two leading slashes. Each matches the root only once both
// are cleaned, so cleaning only the root would leave every file outside it.
// Since v0.45.0 the root and its files are recorded in slash form (#1047);
// before, with `\`, which is a separator only on Windows.
func TestRelativeToSource_AnUncleanUNCRootMatchesOnlyCleaned(t *testing.T) {
	cases := []struct{ root, entry, want string }{
		{"//srv/share/./data", "//srv/share/data/a.txt", "a.txt"},
		{"//srv/share/./data", "//srv/share/data/sub/b.txt", "sub/b.txt"},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases,
			struct{ root, entry, want string }{`\\srv\share\.\data`, `\\srv\share\data\a.txt`, "a.txt"},
			struct{ root, entry, want string }{`\\srv\share\.\data`, `\\srv\share\data\sub\b.txt`, "sub/b.txt"})
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, RelativeToSource(tc.root, tc.entry), "%q under %q", tc.entry, tc.root)
	}
}

// TestComputeDelta_AVersionThatRecordedARelativeRoot pins #1782 for a version
// already stored: a ghostship cycle of "./src" recorded the root so, with its
// files under "src/". The scan keys them "a.txt" and "sub/b.txt", which the
// version's files now match, so nothing is new, and with --track-deletes
// nothing is deleted.
func TestComputeDelta_AVersionThatRecordedARelativeRoot(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	prev := &Manifest{SourcePath: "./src", Files: []FileEntry{
		{Path: "src/a.txt", Size: 3, ModTime: at, S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"},
		{Path: "src/sub/b.txt", Size: 4, ModTime: at, S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"},
	}}
	local := []FileInfo{{Path: "a.txt", Size: 3, ModTime: at}, {Path: "sub/b.txt", Size: 4, ModTime: at}}
	d, err := ComputeDelta(local, prev, &SyncOptions{TrackDeletes: true})
	require.NoError(t, err)
	assert.Empty(t, d.New)
	assert.Empty(t, d.Modified)
	assert.Empty(t, d.Deleted)
	assert.Len(t, d.Same, 2)
}
