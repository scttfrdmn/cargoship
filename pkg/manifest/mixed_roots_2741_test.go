package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// filePaths2741 is the paths of m's files.
func filePaths2741(m *Manifest) []string {
	var out []string
	for _, f := range m.Files {
		out = append(out, f.Path)
	}
	return out
}

// TestMergeChain_ATypeHideFoldsTheWholeKey pins #2741, item 1, as intended.
// #2297's type hide folds a version's whole merge key, root included, when
// its source ignores case. Under --allow-mixed-roots that hides an older
// version's file under another root that differs from the newer one only in
// case, as a volume that ignores case does: on APFS, /Data and /data are one
// directory, so v2's file /data/dir replaced v1's directory /Data/dir; on
// Windows, C:\data\sub replaced C:\Data\Sub. Folding only below the newer
// version's root brought such a file back into the view. Narrowing the fold
// would need both versions' case flags and the platform, so the whole-key
// fold stays: it hides at least what a volume that ignores case would.
func TestMergeChain_ATypeHideFoldsTheWholeKey(t *testing.T) {
	for _, tc := range []struct {
		name           string
		oldRoot, older string
		newRoot, newer string
		oldFolds       bool
	}{
		{"APFS roots /Data and /data", "/Data", "/Data/dir/x", "/data", "/data/dir", true},
		{"a root that keeps case beside one that ignores it", "/Data", "/Data/dir/x", "/data", "/data/dir", false},
		{"Windows nested roots", `C:\Data\Sub`, `C:\Data\Sub\x`, `C:\data`, `C:\data\sub`, true},
		{"one root: Dir/ became the file dir", "/data", "/data/Dir/x", "/data", "/data/dir", false},
		{"one root: the file DIR became dir/", "/data", "/data/DIR", "/data", "/data/dir/y", false},
		{"the root /, a directory as spelled", "/", "/data", "/data", "/data/y", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v1 := recaseVersion(1, "", tc.oldRoot, tc.oldFolds, []FileEntry{fileEntry(tc.older, "d1x", 1)})
			v2 := recaseVersion(2, "u1", tc.newRoot, true, []FileEntry{fileEntry(tc.newer, "d2d", 2)})
			assert.Equal(t, []string{tc.newer}, filePaths2741(MergeChain([]*Manifest{v2, v1})), "hidden: %s", tc.older)
		})
	}
}

// TestDroppedPaths_AnOlderRootsFileAKeptViewHoldsIsKept pins #2741, item 2.
// Under --allow-mixed-roots a kept view places an older version's file
// outside its own root at its whole path, /a/x.txt, while a restore of the
// pruned version that holds it writes it under that version's root, at
// x.txt. The prune named the file it keeps as dropped, and, with no
// tombstone of it, refused a prune that drops nothing. A pruned version's
// file a kept view holds is kept now, at the place its own version gives
// it. One no kept view holds is still dropped.
func TestDroppedPaths_AnOlderRootsFileAKeptViewHoldsIsKept(t *testing.T) {
	vs := []*Manifest{
		recaseVersion(1, "", "/a", false, []FileEntry{fileEntry("/a/x.txt", "d1x", 1)}),
		recaseVersion(2, "u1", "/b", false, []FileEntry{fileEntry("/b/y.txt", "d2y", 2)}),
	}
	plan, dropped := planOf(t, vs, 1)
	require.Equal(t, []string{"u1"}, ids(plan.Prune))
	assert.Empty(t, dropped)
	assert.Empty(t, plan.UnrecordedDrops(dropped))

	// A full version at /b keeps none of /a's.
	full := recaseVersion(2, "", "/b", false, []FileEntry{fileEntry("/b/y.txt", "d2y", 2)})
	_, dropped = planOf(t, []*Manifest{vs[0], full}, 1)
	assert.Equal(t, []string{"/a/x.txt"}, dropped)
}

// TestMergeChain_ARenameOverAViewThatTypeHidOneOfTwoFiles pins what the
// chain keeps in #2741's item 3. #2728's rule proves a rename only in case
// from each entry of the versions before the renaming one, their tombstones
// applied and renames made, but not #2195's type hides. v1, on a source that
// keeps case, stores a.txt and A.txt; v2 stores A.txt/f, so A.txt became a
// directory and its file is hidden; v3, on a source that ignores case,
// stores A.TXT. The chain counts two files at the place before v3 and keeps
// a.txt beside A.TXT, as every merge did before #2703.
//
// A merge over a view of v1 and v2, a fleet writer's cache or the compaction
// a prune makes of v2, counts one, and takes v3's file for a.txt renamed. So
// a prune of v1 that compacts v2 leaves HEAD without a.txt, and names no drop
// of it: a silent shrink, #2789. Nothing here asserts that as intended.
func TestMergeChain_ARenameOverAViewThatTypeHidOneOfTwoFiles(t *testing.T) {
	v1 := recaseVersion(1, "", "/s", false, []FileEntry{fileEntry("/s/a.txt", "d1a", 1), fileEntry("/s/A.txt", "d1A", 1)})
	v2 := recaseVersion(2, "u1", "/s", false, []FileEntry{fileEntry("/s/A.txt/f", "d2f", 2)})
	v3 := recaseVersion(3, "u2", "/s", true, []FileEntry{fileEntry("/s/A.TXT", "d3A", 3)})
	chain := filePaths2741(MergeChain([]*Manifest{v3, v2, v1}))
	assert.ElementsMatch(t, []string{"/s/A.TXT", "/s/a.txt"}, chain, "the chain keeps both")
}

// TestDroppedPaths_EachPrunedCopyOfAFileAKeptViewHoldsIsKept pins #2741
// review, 4. keptEntries recorded a kept view's file at the place only of
// the version the view takes it from, the newest that stores it, so an
// older pruned version's copy of the same file was still named dropped: v1
// and v2 at /a store x.txt, v3 at /b is the only version kept, and v1 and
// v2 are pruned. Each version of the chain whose root holds the path keeps
// it now.
func TestDroppedPaths_EachPrunedCopyOfAFileAKeptViewHoldsIsKept(t *testing.T) {
	vs := []*Manifest{
		recaseVersion(1, "", "/a", false, []FileEntry{fileEntry("/a/x.txt", "d1x", 1)}),
		recaseVersion(2, "u1", "/a", false, []FileEntry{fileEntry("/a/x.txt", "d2x", 2)}),
		recaseVersion(3, "u2", "/b", false, []FileEntry{fileEntry("/b/y.txt", "d3y", 3)}),
	}
	plan, dropped := planOf(t, vs, 1)
	require.ElementsMatch(t, []string{"u1", "u2"}, ids(plan.Prune))
	assert.Empty(t, dropped, "the kept view holds /a/x.txt")
	assert.Empty(t, plan.UnrecordedDrops(dropped))
}
