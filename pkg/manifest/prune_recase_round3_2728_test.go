package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recaseVersion is version n of dataset u1, upload u<n>, at root, building
// on prev ("" for a full version), recording folds as whether its source
// ignores case.
func recaseVersion(n int, prev, root string, folds bool, files []FileEntry, deleted ...string) *Manifest {
	m := datasetVersion(n, prev, tracked(true), files, deleted...)
	m.SourcePath, m.SourceFoldsCase = root, &folds
	return m
}

// TestMergeChain_ARecaseComparesOnlyBelowOneRoot pins #2728's review round
// 3. The re-case rule folded a whole merge key, root included, but a macOS
// or Linux root is keyed as recorded, so under --allow-mixed-roots v2, at
// /data on a source that ignores case, hid v1's /Data/a.txt, a file of
// another directory, /Data, on a source that keeps case. The view lost it,
// and a prune of v1 counted it as kept renamed, so it deleted its only
// copy and named nothing. Two versions' places now compare only below one
// root, as their keys spell it: the prune judges v1's file as if v2's had
// another name.
func TestMergeChain_ARecaseComparesOnlyBelowOneRoot(t *testing.T) {
	versions := func(name string) []*Manifest {
		return []*Manifest{
			recaseVersion(1, "", "/Data", false, []FileEntry{fileEntry("/Data/a.txt", "uploads/u1/files/d1a", 1)}),
			recaseVersion(2, "u1", "/data", true, []FileEntry{fileEntry("/data/"+name, "uploads/u2/files/d2a", 2)}),
		}
	}
	vs := versions("A.txt")
	eff := MergeChain([]*Manifest{vs[1], vs[0]})
	var paths []string
	for _, f := range eff.Files {
		paths = append(paths, f.Path)
	}
	assert.ElementsMatch(t, []string{"/Data/a.txt", "/data/A.txt"}, paths, "/Data/a.txt isn't under /data")

	plan, dropped := planOf(t, vs, 1)
	require.Equal(t, []string{"u1"}, ids(plan.Prune))
	assert.Empty(t, plan.keptFolded)
	_, unrelated := planOf(t, versions("z.txt"), 1)
	assert.Equal(t, unrelated, dropped, "as if v2's file had another name")

	// Under one root the rule holds.
	one := []*Manifest{
		recaseVersion(1, "", "/data", true, []FileEntry{fileEntry("/data/a.txt", "uploads/u1/files/d1a", 1)}),
		recaseVersion(2, "u1", "/data", true, []FileEntry{fileEntry("/data/A.txt", "uploads/u2/files/d2a", 2)}),
	}
	eff = MergeChain([]*Manifest{one[1], one[0]})
	require.Len(t, eff.Files, 1)
	assert.Equal(t, "/data/A.txt", eff.Files[0].Path)
	_, dropped = planOf(t, one, 1)
	assert.Empty(t, dropped)
}

// TestDroppedPaths_ARenamedFileDeletedSinceIsDropped pins #2728's review
// round 3. v2, whose source ignores case, renamed v1's a.txt to A.txt; v3,
// whose source keeps case, recorded A.txt deleted and stored A.TXT, another
// file. The merge hides v1's a.txt, renamed and then deleted, but the
// prune counted it kept because the view held a file at its folded place,
// v3's, which hid nothing. A prune of v1 and v2 deleted its only copy and
// named nothing. The view's file there must now be of a version that hid
// it.
func TestDroppedPaths_ARenamedFileDeletedSinceIsDropped(t *testing.T) {
	vs := []*Manifest{
		recaseVersion(1, "", "/src", true, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1)}),
		recaseVersion(2, "u1", "/src", true, []FileEntry{fileEntry("/src/A.txt", "uploads/u2/files/d2a", 2)}),
		recaseVersion(3, "u2", "/src", false, []FileEntry{fileEntry("/src/A.TXT", "uploads/u3/files/d3a", 3)}, "/src/A.txt"),
	}
	plan, dropped := planOf(t, vs, 1)
	require.Equal(t, []string{"u2", "u1"}, ids(plan.Prune))
	assert.Equal(t, []string{"/src/A.txt", "/src/a.txt"}, dropped)

	// When the version that stores A.TXT renamed it again, on a source
	// that ignores case, the file is kept under its newest name.
	vs[2] = recaseVersion(3, "u2", "/src", true, []FileEntry{fileEntry("/src/A.TXT", "uploads/u3/files/d3a", 3)})
	_, dropped = planOf(t, vs, 1)
	assert.Empty(t, dropped)
}
