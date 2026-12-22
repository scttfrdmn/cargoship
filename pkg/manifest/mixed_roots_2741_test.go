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

// TestMergeChain_ATypeHideComparesOnlyBelowOneRoot pins #2741, item 1.
// #2297's type hide folded a whole merge key, root included, so under
// --allow-mixed-roots v2, at /data on a source that ignores case, storing
// the file /data/dir, hid v1's /Data/dir/x, a file of another directory,
// /Data, on a source that keeps case. The view lost it. Only the part of a
// place below the newer version's root is folded now, as #2728 review round
// 3 folds it for a rename. Under one root the hide holds.
func TestMergeChain_ATypeHideComparesOnlyBelowOneRoot(t *testing.T) {
	v1 := recaseVersion(1, "", "/Data", false, []FileEntry{fileEntry("/Data/dir/x", "d1x", 1)})
	v2 := recaseVersion(2, "u1", "/data", true, []FileEntry{fileEntry("/data/dir", "d2d", 2)})
	assert.ElementsMatch(t, []string{"/Data/dir/x", "/data/dir"}, filePaths2741(MergeChain([]*Manifest{v2, v1})),
		"/Data/dir/x isn't under /data")

	for _, tc := range []struct{ root, older, newer string }{
		{"/data", "/data/Dir/x", "/data/dir"}, // Dir/ became the file dir
		{"/data", "/data/DIR", "/data/dir/y"}, // the file DIR became dir/
		{"/", "/data", "/data/y"},             // the root, a directory as spelled
	} {
		v1 := recaseVersion(1, "", tc.root, false, []FileEntry{fileEntry(tc.older, "d1x", 1)})
		v2 := recaseVersion(2, "u1", "/data", true, []FileEntry{fileEntry(tc.newer, "d2d", 2)})
		assert.Equal(t, []string{tc.newer}, filePaths2741(MergeChain([]*Manifest{v2, v1})), "hidden: %s", tc.older)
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

// TestMergeChain_ARenameOverAViewThatTypeHidOneOfTwoFiles pins #2741, item 3,
// as intended. #2728's rule proves a rename only in case from each entry of
// the versions before the renaming one, their tombstones applied and renames
// made, but not #2195's type hides. v1, on a source that keeps case, stores
// a.txt and A.txt; v2 stores A.txt/f, so A.txt became a directory and its
// file is hidden; v3, on a source that ignores case, stores A.TXT. The chain
// counts two files at the place before v3 and keeps a.txt beside A.TXT, as
// every merge did before #2703. A merge over a view of v1 and v2, a fleet
// writer's cache or the compaction a prune makes of v2, counts one, and
// takes v3's file for a.txt renamed. It runs one way only: the chain keeps
// both, so nothing it holds is lost, and a prune judges by the chain, which
// keeps a.txt's copy.
func TestMergeChain_ARenameOverAViewThatTypeHidOneOfTwoFiles(t *testing.T) {
	v1 := recaseVersion(1, "", "/s", false, []FileEntry{fileEntry("/s/a.txt", "d1a", 1), fileEntry("/s/A.txt", "d1A", 1)})
	v2 := recaseVersion(2, "u1", "/s", false, []FileEntry{fileEntry("/s/A.txt/f", "d2f", 2)})
	v3 := recaseVersion(3, "u2", "/s", true, []FileEntry{fileEntry("/s/A.TXT", "d3A", 3)})
	chain := filePaths2741(MergeChain([]*Manifest{v3, v2, v1}))
	over := filePaths2741(MergeChain([]*Manifest{v3, MergeView([]*Manifest{v2, v1})}))
	assert.ElementsMatch(t, []string{"/s/A.TXT", "/s/a.txt"}, chain, "the chain keeps both")
	assert.ElementsMatch(t, []string{"/s/A.TXT"}, over, "over the view, a rename")
	assert.Subset(t, chain, over, "one way only")

	plan, dropped := planOf(t, []*Manifest{v1, v2, v3}, 2)
	require.Equal(t, []string{"u1"}, ids(plan.Prune))
	assert.NotContains(t, dropped, "/s/a.txt", "the prune keeps a.txt's copy")
}
