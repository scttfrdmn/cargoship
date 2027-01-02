package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDroppedPaths_ARenameOnlyInCaseDropsNoFile pins #2703's prune half. A
// kept version's file at the place of a pruned version's file under another
// case of its ASCII letters, from a version whose source ignores case, is
// the pruned file renamed: MergeChain hides the old name, so it isn't a file
// the prune drops from the backup, and a prune of a dataset whose syncs
// don't track deletes isn't refused for it. As in the merge, the kept file's
// version decides, whatever the pruned one records (#2728 review). Of a kept
// version whose source keeps case, or that records nothing, the two names
// are two files, compared exactly as before. #2728 review: so are they of a
// kept version that doesn't build on the pruned one, as a full version
// doesn't: the merge hides the old name only in the chain that renamed it.
func TestDroppedPaths_ARenameOnlyInCaseDropsNoFile(t *testing.T) {
	off := tracked(false)
	folding := func(folds string, m *Manifest) *Manifest {
		m.SourcePath = "/src"
		if folds != "" {
			m.SourceFoldsCase = tracked(folds == "true")
		}
		return m
	}
	for _, tc := range []struct {
		name    string
		vs      []*Manifest // oldest first; keep-last 2 prunes v1
		dropped []string
	}{
		{name: "an incremental version renamed it",
			vs: []*Manifest{
				folding("true", datasetVersion(1, "", off, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1), fileEntry("/src/b", "uploads/u1/files/d1b", 1)})),
				folding("true", datasetVersion(2, "u1", off, []FileEntry{fileEntry("/src/A.txt", "uploads/u2/files/d2a", 2)})),
				folding("true", datasetVersion(3, "u2", off, []FileEntry{fileEntry("/src/e", "uploads/u3/files/d3e", 3)})),
			}},
		{name: "a full version found it renamed, but doesn't build on it",
			vs: []*Manifest{
				folding("true", datasetVersion(1, "", off, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1)})),
				folding("true", datasetVersion(2, "", off, []FileEntry{fileEntry("/src/A.txt", "uploads/u2/files/d2a", 2)})),
				folding("true", datasetVersion(3, "u2", off, []FileEntry{fileEntry("/src/e", "uploads/u3/files/d3e", 3)})),
			},
			dropped: []string{"/src/a.txt"}},
		// #2728 review: the merge hides v1's a.txt by v2's answer alone.
		{name: "an incremental version renamed a version that records nothing",
			vs: []*Manifest{
				folding("", datasetVersion(1, "", off, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1), fileEntry("/src/b", "uploads/u1/files/d1b", 1)})),
				folding("true", datasetVersion(2, "u1", off, []FileEntry{fileEntry("/src/A.txt", "uploads/u2/files/d2a", 2)})),
				folding("true", datasetVersion(3, "u2", off, []FileEntry{fileEntry("/src/e", "uploads/u3/files/d3e", 3)})),
			}},
		{name: "a pruned version of a source that kept case",
			vs: []*Manifest{
				folding("false", datasetVersion(1, "", off, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1)})),
				folding("true", datasetVersion(2, "u1", off, []FileEntry{fileEntry("/src/A.txt", "uploads/u2/files/d2a", 2)})),
				folding("true", datasetVersion(3, "u2", off, []FileEntry{fileEntry("/src/e", "uploads/u3/files/d3e", 3)})),
			}},
		{name: "a pruned version that records nothing",
			vs: []*Manifest{
				folding("", datasetVersion(1, "", off, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1)})),
				folding("true", datasetVersion(2, "u1", off, []FileEntry{fileEntry("/src/A.txt", "uploads/u2/files/d2a", 2)})),
				folding("true", datasetVersion(3, "u2", off, []FileEntry{fileEntry("/src/e", "uploads/u3/files/d3e", 3)})),
			}},
		{name: "a kept file of a source that keeps case",
			vs: []*Manifest{
				folding("true", datasetVersion(1, "", off, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1)})),
				folding("false", datasetVersion(2, "", off, []FileEntry{fileEntry("/src/A.txt", "uploads/u2/files/d2a", 2)})),
				folding("true", datasetVersion(3, "u2", off, []FileEntry{fileEntry("/src/e", "uploads/u3/files/d3e", 3)})),
			},
			dropped: []string{"/src/a.txt"}},
		{name: "a kept file of a version that records nothing",
			vs: []*Manifest{
				folding("true", datasetVersion(1, "", off, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1)})),
				folding("", datasetVersion(2, "", off, []FileEntry{fileEntry("/src/A.txt", "uploads/u2/files/d2a", 2)})),
				folding("true", datasetVersion(3, "u2", off, []FileEntry{fileEntry("/src/e", "uploads/u3/files/d3e", 3)})),
			},
			dropped: []string{"/src/a.txt"}},
		{name: "a letter beyond ASCII",
			vs: []*Manifest{
				folding("true", datasetVersion(1, "", off, []FileEntry{fileEntry("/src/ä.txt", "uploads/u1/files/d1a", 1)})),
				folding("true", datasetVersion(2, "", off, []FileEntry{fileEntry("/src/Ä.txt", "uploads/u2/files/d2a", 2)})),
				folding("true", datasetVersion(3, "u2", off, []FileEntry{fileEntry("/src/e", "uploads/u3/files/d3e", 3)})),
			},
			dropped: []string{"/src/ä.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, dropped := planOf(t, tc.vs, 2)
			require.Equal(t, []string{"u1"}, ids(plan.Prune))
			assert.Equal(t, tc.dropped, dropped)
			assert.Equal(t, tc.dropped, plan.UnrecordedDrops(dropped), "the dataset doesn't track deletes")
			assert.Empty(t, plan.TypeChanges(dropped))

			// A delete of v1 reads only the kept versions (#1891).
			byID := map[string]*Manifest{}
			for _, v := range tc.vs[1:] {
				byID[v.UploadID] = v
			}
			del := &PrunePlan{Keep: plan.Keep, Prune: plan.Prune}
			want := tc.dropped
			if tc.vs[1].PreviousManifestID != "" {
				want = nil // v2 doesn't resolve without v1, so each of v1's files is dropped
				for _, f := range tc.vs[0].Files {
					want = append(want, f.Path)
				}
			}
			got, err := del.DroppedPathsByEntries(context.Background(), chainFetch(byID), nil)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			assert.Equal(t, want, del.UnrecordedDrops(got))
		})
	}
}
