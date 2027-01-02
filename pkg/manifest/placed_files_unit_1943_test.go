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
// #1982: of one version's two entries, only when they hold the same bytes
// (sameBytes); of two contents, which nothing orders, neither is the file
// at the place, which is left out, so a scan stores the file again.
func TestPlacedFiles_TheEntryThatPlacesFirstWins(t *testing.T) {
	type e struct {
		path, key string
		depth     int
		sum       string
	}
	for _, c := range []struct {
		name, root string
		files      []e
		want       string // the S3Key of the entry at x.txt, or "" for none
	}{
		{"one version's same bytes, the root as spelled first", "//SRV/share",
			[]e{{"//SRV/share/x.txt", "a", 0, "s"}, {"//srv/share/x.txt", "b", 0, "s"}}, "a"},
		{"one version's same bytes, the root as spelled last", "//srv/share",
			[]e{{"//SRV/share/x.txt", "a", 0, "s"}, {"//srv/share/x.txt", "b", 0, "s"}}, "b"},
		{"one version's two contents, the root as spelled first", "//SRV/share",
			[]e{{"//SRV/share/x.txt", "a", 0, "s1"}, {"//srv/share/x.txt", "b", 0, "s2"}}, ""},
		{"one version's two contents, the root as spelled last", "//srv/share",
			[]e{{"//SRV/share/x.txt", "a", 0, "s1"}, {"//srv/share/x.txt", "b", 0, "s2"}}, ""},
		{"one version's copies with no record of their bytes", "//SRV/share",
			[]e{{"//SRV/share/x.txt", "a", 0, ""}, {"//srv/share/x.txt", "b", 0, ""}}, ""},
		{"one version's path in two separators, the first, as before (#1004)", `C:\Data`,
			[]e{{`C:\Data\x.txt`, "a", 0, "s1"}, {"C:/Data/x.txt", "b", 0, "s2"}}, "a"},
		{"the newer version over the root as spelled", "//SRV/share",
			[]e{{"//SRV/share/x.txt", "old", 1, ""}, {"//srv/share/x.txt", "new", 0, ""}}, "new"},
		{"the newer version first, over the root as spelled", "//SRV/share",
			[]e{{"//srv/share/x.txt", "new", 0, ""}, {"//SRV/share/x.txt", "old", 1, ""}}, "new"},
		{"one path, the older version first", "//SRV/share",
			[]e{{"//srv/share/x.txt", "old", 1, ""}, {"//srv/share/x.txt", "new", 0, ""}}, "new"},
		{"one path, the newer version first", "//SRV/share",
			[]e{{"//srv/share/x.txt", "new", 0, ""}, {"//srv/share/x.txt", "old", 1, ""}}, "new"},
		{"one path from one version, the last", "//SRV/share",
			[]e{{"//SRV/share/x.txt", "part1", 0, ""}, {"//SRV/share/x.txt", "part2", 0, ""}}, "part2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &Manifest{SourcePath: c.root}
			for _, f := range c.files {
				m.Files = append(m.Files, FileEntry{Path: f.path, S3Key: f.key, chainDepth: f.depth, Checksum: f.sum, ObjectETag: "e", Mode: new(uint32(0o644))})
			}
			got := PlacedFiles(m)
			if c.want == "" {
				assert.Empty(t, got, "two copies that nothing orders")
				return
			}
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
	for _, sum := range []string{"", "s"} {
		m := &Manifest{SourcePath: "//SRV/share", Files: []FileEntry{
			{Path: "//SRV/share/x.txt", S3Key: "a", Checksum: "s", ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "//srv/share/x.txt", S3Key: "b1", Checksum: sum, ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "//srv/share/x.txt", S3Key: "b2", Checksum: sum, ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "//SRV/share/x.txt", S3Key: "a2", Checksum: "s", ObjectETag: "e", Mode: new(uint32(0o644))},
		}}
		index, shadowed := placeFiles(m)
		require.Len(t, index, 1)
		if sum == "" {
			assert.Empty(t, index["x.txt"].S3Key, "#1982: two contents, which nothing orders, are stored again")
			assert.Equal(t, "//SRV/share/x.txt", index["x.txt"].Path)
		} else {
			assert.Equal(t, "a2", index["x.txt"].S3Key)
		}
		assert.Equal(t, []string{"//srv/share/x.txt"}, shadowed, "once")
	}

	m := &Manifest{SourcePath: "//SRV/share", Files: []FileEntry{
		{Path: "//srv/share/x.txt", S3Key: "new", ObjectETag: "e", Mode: new(uint32(0o644))},
		{Path: "//srv/share/x.txt", S3Key: "old", chainDepth: 1, ObjectETag: "e", Mode: new(uint32(0o644))},
	}}
	index, shadowed := placeFiles(m)
	assert.Equal(t, "new", index["x.txt"].S3Key)
	assert.Empty(t, shadowed, "the path still holds the newer copy")
}
