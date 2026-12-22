package manifest

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMergeChain_ARecaseHidesOnlyAFileProvablyRenamed pins #2728's review
// round 4. A newer version whose source ignores case hid an older entry at
// its place under another case whenever it stored a file there. But it
// proves a rename only when the versions before it held one file at that
// place and it holds one. v1, on a source that keeps case, stored a.txt and
// A.txt, two files; v2, on one that ignores case, stored A.txt, changed:
// the merge hid v1's a.txt, and a prune of v1 deleted its only copy and
// named nothing. Any place the versions before the newer one held under two
// spellings, as the place compares folded whole, root included, is now
// merged as before #2703, keeping both.
func TestMergeChain_ARecaseHidesOnlyAFileProvablyRenamed(t *testing.T) {
	v := func(n int, root string, folds bool, files []string, deleted ...string) *Manifest {
		prev := ""
		if n > 1 {
			prev = "u" + string(rune('0'+n-1))
		}
		var fs []FileEntry
		for _, f := range files {
			fs = append(fs, fileEntry(f, "d"+string(rune('0'+n))+f, int64(n)))
		}
		return recaseVersion(n, prev, root, folds, fs, deleted...)
	}
	for _, tc := range []struct {
		name     string
		versions []*Manifest // oldest first
		view     []string
		dropped  []string // by a prune that keeps the newest version; nil when not checked
		renamed  bool     // whether the prune counts a pruned file kept under another case
	}{
		// The review's case: no rename is proved, so both are kept.
		{"two spellings in one version", []*Manifest{
			v(1, "/src", false, []string{"/src/a.txt", "/src/A.txt"}),
			v(2, "/src", true, []string{"/src/A.txt"}),
		}, []string{"/src/A.txt", "/src/a.txt"}, []string{}, false},
		{"two spellings in two versions", []*Manifest{
			v(1, "/src", false, []string{"/src/a.txt"}),
			v(2, "/src", false, []string{"/src/A.txt"}), // a.txt is unchanged, so not listed
			v(3, "/src", true, []string{"/src/A.txt"}),
		}, []string{"/src/A.txt", "/src/a.txt"}, []string{}, false},
		{"a version between that keeps case stores a third spelling", []*Manifest{
			v(1, "/src", false, []string{"/src/a.txt"}),
			v(2, "/src", false, []string{"/src/A.TXT"}),
			v(3, "/src", true, []string{"/src/A.txt"}),
		}, []string{"/src/A.TXT", "/src/A.txt", "/src/a.txt"}, []string{}, false},
		{"a compaction that holds both spellings", []*Manifest{
			v(1, "/src", true, []string{"/src/a.txt", "/src/A.txt"}), // one answer, its newest version's
			v(2, "/src", true, []string{"/src/A.txt"}),
		}, []string{"/src/A.txt", "/src/a.txt"}, []string{}, false},
		{"the newer version stores two spellings", []*Manifest{
			v(1, "/src", false, []string{"/src/a.txt"}),
			v(2, "/src", true, []string{"/src/A.txt", "/src/A.TXT"}),
		}, []string{"/src/A.TXT", "/src/A.txt", "/src/a.txt"}, []string{}, false},
		{"mixed roots: another root's spelling of the place", []*Manifest{
			v(1, "/data", false, []string{"/data/a.txt"}),
			v(2, "/Data", false, []string{"/Data/a.txt"}),
			v(3, "/data", true, []string{"/data/A.txt"}),
		}, []string{"/Data/a.txt", "/data/A.txt", "/data/a.txt"}, nil, false},

		// Proved: each version before the newer one held one file there.
		{"a rename", []*Manifest{
			v(1, "/src", false, []string{"/src/a.txt"}),
			v(2, "/src", true, []string{"/src/A.txt"}),
		}, []string{"/src/A.txt"}, []string{}, true},
		{"a rename back", []*Manifest{
			v(1, "/src", false, []string{"/src/a.txt"}),
			v(2, "/src", true, []string{"/src/A.txt"}),
			v(3, "/src", true, []string{"/src/a.txt"}),
		}, []string{"/src/a.txt"}, []string{}, true},
		{"the other spelling was deleted first", []*Manifest{
			v(1, "/src", false, []string{"/src/a.txt", "/src/A.TXT"}),
			v(2, "/src", false, nil, "/src/A.TXT"),
			v(3, "/src", true, []string{"/src/A.txt"}),
		}, []string{"/src/A.txt"}, []string{"/src/A.TXT"}, true},
		{"a rename changed since on a source that keeps case", []*Manifest{
			v(1, "/src", false, []string{"/src/a.txt"}),
			v(2, "/src", true, []string{"/src/A.txt"}),
			v(3, "/src", false, []string{"/src/A.txt"}),
		}, []string{"/src/A.txt"}, []string{}, true},
		{"a rename renamed again", []*Manifest{
			v(1, "/src", false, []string{"/src/a.txt"}),
			v(2, "/src", true, []string{"/src/A.txt"}),
			v(3, "/src", true, []string{"/src/A.TXT"}),
		}, []string{"/src/A.TXT"}, []string{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := slices.Clone(tc.versions)
			slices.Reverse(chain)
			var paths []string
			for _, f := range MergeChain(chain).Files {
				paths = append(paths, f.Path)
			}
			slices.Sort(paths)
			assert.Equal(t, tc.view, paths, "the view")
			if tc.dropped == nil {
				return
			}
			plan, dropped := planOf(t, tc.versions, 1)
			require.Len(t, plan.Prune, len(tc.versions)-1)
			if dropped == nil {
				dropped = []string{}
			}
			assert.Equal(t, tc.dropped, dropped, "the files a prune of the older versions drops")
			assert.Equal(t, tc.renamed, len(plan.keptFolded) > 0, "whether the prune counts a file renamed: %v", plan.keptFolded)
		})
	}

	// As of a version before the rename, nothing is hidden.
	vs := []*Manifest{
		v(1, "/src", false, []string{"/src/a.txt"}),
		v(2, "/src", false, []string{"/src/b.txt"}),
		v(3, "/src", true, []string{"/src/A.txt"}),
	}
	eff := MergeChain([]*Manifest{vs[1], vs[0]})
	require.Len(t, eff.Files, 2)
}
