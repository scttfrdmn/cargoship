package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPlacedFiles_TheEntryThatPlacesFirstWins pins placedFirst's rules for
// two entries at one place (#1943 review round 2): the newer version's (the
// lower chainDepth, as MergeChain sets it) wins, whichever comes first and
// whichever is under the root as spelled; of one version's, the one under
// the root as the manifest spells it wins, whichever comes first; and of one
// path from one version, as a split file's parts, the last, as before.
func TestPlacedFiles_TheEntryThatPlacesFirstWins(t *testing.T) {
	type e struct {
		path, key string
		depth     int
	}
	for _, c := range []struct {
		name, root string
		files      []e
		want       string // the S3Key of the entry at x.txt
	}{
		{"one version, the root as spelled first", "//SRV/share",
			[]e{{"//SRV/share/x.txt", "a", 0}, {"//srv/share/x.txt", "b", 0}}, "a"},
		{"one version, the root as spelled last", "//srv/share",
			[]e{{"//SRV/share/x.txt", "a", 0}, {"//srv/share/x.txt", "b", 0}}, "b"},
		{"the newer version over the root as spelled", "//SRV/share",
			[]e{{"//SRV/share/x.txt", "old", 1}, {"//srv/share/x.txt", "new", 0}}, "new"},
		{"the newer version first, over the root as spelled", "//SRV/share",
			[]e{{"//srv/share/x.txt", "new", 0}, {"//SRV/share/x.txt", "old", 1}}, "new"},
		{"one path, the older version first", "//SRV/share",
			[]e{{"//srv/share/x.txt", "old", 1}, {"//srv/share/x.txt", "new", 0}}, "new"},
		{"one path, the newer version first", "//SRV/share",
			[]e{{"//srv/share/x.txt", "new", 0}, {"//srv/share/x.txt", "old", 1}}, "new"},
		{"one path from one version, the last", "//SRV/share",
			[]e{{"//SRV/share/x.txt", "part1", 0}, {"//SRV/share/x.txt", "part2", 0}}, "part2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &Manifest{SourcePath: c.root}
			for _, f := range c.files {
				m.Files = append(m.Files, FileEntry{Path: f.path, S3Key: f.key, chainDepth: f.depth})
			}
			got := PlacedFiles(m)
			require.Len(t, got, 1)
			assert.Equal(t, c.want, got["x.txt"].S3Key)
		})
	}
}

// TestPlaceFiles_ShadowedSpellings pins the paths placeFiles returns as
// shadowed: another spelling of the file a place holds, once, though it is a
// split file's two parts and the spelling that wins has parts on either side
// of them; and never the path of the entry that wins, as an older version's
// copy at a newer one's path, which a tombstone would take from the dataset.
func TestPlaceFiles_ShadowedSpellings(t *testing.T) {
	m := &Manifest{SourcePath: "//SRV/share", Files: []FileEntry{
		{Path: "//SRV/share/x.txt", S3Key: "a"},
		{Path: "//srv/share/x.txt", S3Key: "b1"},
		{Path: "//srv/share/x.txt", S3Key: "b2"},
		{Path: "//SRV/share/x.txt", S3Key: "a2"},
	}}
	index, shadowed := placeFiles(m)
	require.Len(t, index, 1)
	assert.Equal(t, "a2", index["x.txt"].S3Key)
	assert.Equal(t, []string{"//srv/share/x.txt"}, shadowed, "once")

	m = &Manifest{SourcePath: "//SRV/share", Files: []FileEntry{
		{Path: "//srv/share/x.txt", S3Key: "new"},
		{Path: "//srv/share/x.txt", S3Key: "old", chainDepth: 1},
	}}
	index, shadowed = placeFiles(m)
	assert.Equal(t, "new", index["x.txt"].S3Key)
	assert.Empty(t, shadowed, "the path still holds the newer copy")
}
