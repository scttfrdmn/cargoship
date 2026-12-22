package manifest

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMergeChain_ARecaseProofCountsEveryEntryAndStopsAtATombstone pins
// #2728's review round 5, two holes in the rename proof (recaseLedger).
//
// The proof counted only stored entries, so v1, on a source that keeps case,
// holding a.txt and an A.txt it recorded with no S3Key (a failed run's
// entry, or a reference to another's bytes), held one file at the place, and
// v2's A.txt, on a source that ignores case, proved a rename of a.txt: the
// merge hid v1's a.txt, and a prune of v1 deleted its only copy and named
// nothing. Every entry counts now, in the versions before the renaming one
// and in it.
//
// And renamed followed an entry's name to the first rename without looking
// for a tombstone of it: given v1 storing a.txt, v2 deleting it, v3 storing a
// new a.txt and v4, on a source that ignores case, storing A.txt, v1's a.txt
// was renamed to v4's A.txt. The merge's tombstone filter took v1's entry
// out first, so the view and the prune were right, but the ledger itself
// claimed the rename: a tombstone before the first rename now ends it.
func TestMergeChain_ARecaseProofCountsEveryEntryAndStopsAtATombstone(t *testing.T) {
	unstored := func(p string) FileEntry { return FileEntry{Path: p, Size: 1} }
	v := func(n int, folds bool, files []FileEntry, deleted ...string) *Manifest {
		prev := ""
		if n > 1 {
			prev = "u" + string(rune('0'+n-1))
		}
		return recaseVersion(n, prev, "/src", folds, files, deleted...)
	}
	stored := func(n int, p string) FileEntry { return fileEntry(p, "d"+string(rune('0'+n))+p, int64(n)) }
	for _, tc := range []struct {
		name     string
		versions []*Manifest // oldest first
		view     []string
		dropped  []string // by a prune that keeps the newest version
		entry    entryAt  // an entry of the oldest version, as the chain is indexed
		renamed  bool     // whether the ledger renames it
		kept     bool     // whether the prune counts it kept under another name
	}{
		{"an unstored entry of the other spelling before", []*Manifest{
			v(1, false, []FileEntry{stored(1, "/src/a.txt"), unstored("/src/A.txt")}),
			v(2, true, []FileEntry{stored(2, "/src/A.txt")}),
		}, []string{"/src/A.txt", "/src/a.txt"}, []string{}, entryAt{1, 0}, false, false},
		{"an unstored entry of the old spelling in the renaming version", []*Manifest{
			v(1, false, []FileEntry{stored(1, "/src/a.txt")}),
			v(2, true, []FileEntry{stored(2, "/src/A.txt"), unstored("/src/a.txt")}),
		}, []string{"/src/A.txt", "/src/a.txt"}, []string{}, entryAt{1, 0}, false, false},
		// Found by TestMergeChain_RecaseModel: v2's own tombstone of a.txt
		// left A.TXT the one file before it. But v2's record is also a.txt
		// renamed and A.TXT deleted, read through A.txt, so not tombstoned.
		{"the renaming version's own tombstone of the other file", []*Manifest{
			v(1, false, []FileEntry{stored(1, "/src/a.txt"), stored(1, "/src/A.TXT")}),
			v(2, true, []FileEntry{stored(2, "/src/A.txt")}, "/src/a.txt"),
		}, []string{"/src/A.TXT", "/src/A.txt"}, []string{"/src/a.txt"}, entryAt{1, 1}, false, false},
		{"a tombstone before the rename", []*Manifest{
			v(1, true, []FileEntry{stored(1, "/src/a.txt")}),
			v(2, false, nil, "/src/a.txt"),
			v(3, false, []FileEntry{stored(3, "/src/a.txt")}), // another file
			v(4, true, []FileEntry{stored(4, "/src/A.txt")}),
		}, []string{"/src/A.txt"}, []string{"/src/a.txt"}, entryAt{3, 0}, false, false},

		// Found by TestMergeChain_RecaseModel: v3 renamed the file back,
		// recorded with no S3Key. Round 5 brought v1's a.txt back, as its
		// newest copy, but a view of v1 and v2 holds A.txt alone, so the
		// merge over it held nothing at a.txt (round 6). The rename ended
		// the name, and the prune names both.
		{"a file recorded at the old name again", []*Manifest{
			v(1, false, []FileEntry{stored(1, "/src/a.txt")}),
			v(2, true, []FileEntry{stored(2, "/src/A.txt")}),
			v(3, false, []FileEntry{unstored("/src/a.txt")}, "/src/A.txt"),
		}, []string{}, []string{"/src/A.txt", "/src/a.txt"}, entryAt{2, 0}, true, false},

		// Found by TestMergeChain_RecaseModel: as above, after the renamed
		// file was deleted.
		{"a file recorded at the old name again after a delete", []*Manifest{
			v(1, false, []FileEntry{stored(1, "/src/a.txt")}),
			v(2, true, []FileEntry{stored(2, "/src/A.txt")}),
			v(3, false, []FileEntry{stored(3, "/src/b.txt")}, "/src/A.txt"),
			v(4, false, []FileEntry{unstored("/src/a.txt")}),
		}, []string{"/src/b.txt"}, []string{"/src/A.txt", "/src/a.txt"}, entryAt{3, 0}, true, false},

		// Still proved: an unstored entry of the same spelling is the file.
		{"an unstored entry of the file's own name", []*Manifest{
			v(1, false, []FileEntry{stored(1, "/src/a.txt")}),
			v(2, false, []FileEntry{unstored("/src/a.txt")}),
			v(3, true, []FileEntry{stored(3, "/src/A.txt")}),
		}, []string{"/src/A.txt"}, []string{}, entryAt{2, 0}, true, true},
		{"a tombstone after the rename", []*Manifest{
			v(1, false, []FileEntry{stored(1, "/src/a.txt")}),
			v(2, true, []FileEntry{stored(2, "/src/A.txt")}),
			v(3, false, []FileEntry{stored(3, "/src/b.txt")}, "/src/A.txt"),
		}, []string{"/src/b.txt"}, []string{"/src/A.txt", "/src/a.txt"}, entryAt{2, 0}, true, false}, // both names of the deleted file
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := slices.Clone(tc.versions)
			slices.Reverse(chain)
			paths := []string{}
			for _, f := range MergeChain(chain).Files {
				paths = append(paths, f.Path)
			}
			slices.Sort(paths)
			assert.Equal(t, tc.view, paths, "the view")

			key, _ := mergeKeys(chain)
			_, renamed := newRecaseLedger(chain, key, false).renamed(tc.entry.depth, tc.entry.i)
			assert.Equal(t, tc.renamed, renamed, "whether the ledger renames %s", chain[tc.entry.depth].Files[tc.entry.i].Path)

			plan, dropped := planOf(t, tc.versions, 1)
			require.Len(t, plan.Prune, len(tc.versions)-1)
			if dropped == nil {
				dropped = []string{}
			}
			assert.Equal(t, tc.dropped, dropped, "the files a prune of the older versions drops")
			e := chain[tc.entry.depth]
			place := strings.TrimPrefix(e.Files[tc.entry.i].Path, "/src/")
			assert.Equal(t, tc.kept, plan.keptFolded[recasedAt{version: e.UploadID, place: place}],
				"whether the prune keeps %s's %s as renamed: %v", e.UploadID, place, plan.keptFolded)
		})
	}
}
