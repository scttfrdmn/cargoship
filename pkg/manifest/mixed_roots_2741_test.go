package manifest

import (
	"context"
	"fmt"
	"strconv"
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
			v1 := recaseVersion(1, "", tc.oldRoot, tc.oldFolds, []FileEntry{fileEntry(tc.older, "uploads/u1/files/d1x", 1)})
			v2 := recaseVersion(2, "u1", tc.newRoot, true, []FileEntry{fileEntry(tc.newer, "uploads/u2/files/d2d", 2)})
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
		recaseVersion(1, "", "/a", false, []FileEntry{fileEntry("/a/x.txt", "uploads/u1/files/d1x", 1)}),
		recaseVersion(2, "u1", "/b", false, []FileEntry{fileEntry("/b/y.txt", "uploads/u2/files/d2y", 2)}),
	}
	plan, dropped := planOf(t, vs, 1)
	require.Equal(t, []string{"u1"}, ids(plan.Prune))
	assert.Empty(t, dropped)
	assert.Empty(t, plan.UnrecordedDrops(dropped))

	// A full version at /b keeps none of /a's.
	full := recaseVersion(2, "", "/b", false, []FileEntry{fileEntry("/b/y.txt", "uploads/u2/files/d2y", 2)})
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
// a prune makes of v2, counted one, and took v3's file for a.txt renamed, so
// a prune of v1 that compacted v2 left HEAD without a.txt, and named no drop
// of it (#2789). The view records the type-hidden A.txt now, with no S3Key,
// and the merge over it keeps both, as the chain does.
func TestMergeChain_ARenameOverAViewThatTypeHidOneOfTwoFiles(t *testing.T) {
	v1 := recaseVersion(1, "", "/s", false, []FileEntry{fileEntry("/s/a.txt", "uploads/u1/files/d1a", 1), fileEntry("/s/A.txt", "uploads/u1/files/d1A", 1)})
	v2 := recaseVersion(2, "u1", "/s", false, []FileEntry{fileEntry("/s/A.txt/f", "uploads/u2/files/d2f", 2)})
	v3 := recaseVersion(3, "u2", "/s", true, []FileEntry{fileEntry("/s/A.TXT", "uploads/u3/files/d3A", 3)})
	chain := filePaths2741(MergeChain([]*Manifest{v3, v2, v1}))
	assert.ElementsMatch(t, []string{"/s/A.TXT", "/s/a.txt"}, chain, "the chain keeps both")
	view := MergeView([]*Manifest{v2, v1})
	view.PreviousManifestID = ""
	assert.ElementsMatch(t, []string{"/s/A.TXT", "/s/a.txt"}, filePaths2741(MergeChain([]*Manifest{v3, view})),
		"and so does the merge over the view (#2789)")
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
		recaseVersion(1, "", "/a", false, []FileEntry{fileEntry("/a/x.txt", "uploads/u1/files/d1x", 1)}),
		recaseVersion(2, "u1", "/a", false, []FileEntry{fileEntry("/a/x.txt", "uploads/u2/files/d2x", 2)}),
		recaseVersion(3, "u2", "/b", false, []FileEntry{fileEntry("/b/y.txt", "uploads/u3/files/d3y", 3)}),
	}
	plan, dropped := planOf(t, vs, 1)
	require.ElementsMatch(t, []string{"u1", "u2"}, ids(plan.Prune))
	assert.Empty(t, dropped, "the kept view holds /a/x.txt")
	assert.Empty(t, plan.UnrecordedDrops(dropped))
}

// chain2741 is n versions of a dataset at root, v1 storing files files and
// each later one a changed copy of one of them, the last at last, storing a
// file of its own: a chain of one root when last is root.
func chain2741(n, files int, root, last string) []*Manifest {
	v1 := make([]FileEntry, files)
	for i := range v1 {
		v1[i] = fileEntry(fmt.Sprintf("%s/f%d", root, i), fmt.Sprintf("d1f%d", i), 1)
	}
	vs := []*Manifest{recaseVersion(1, "", root, false, v1)}
	for k := 2; k < n; k++ {
		vs = append(vs, recaseVersion(k, "u"+strconv.Itoa(k-1), root, false,
			[]FileEntry{fileEntry(fmt.Sprintf("%s/f%d", root, k%files), fmt.Sprintf("d%df", k), int64(k))}))
	}
	return append(vs, recaseVersion(n, "u"+strconv.Itoa(n-1), last, false,
		[]FileEntry{fileEntry(last+"/y.txt", fmt.Sprintf("d%dy", n), int64(n))}))
}

// TestDroppedPaths_KeptEntriesGrowWithTheStoredCopies pins #2741 review
// round 2. keptView recorded each file a kept view holds at the place of
// every version of the chain whose root holds it, whether or not that
// version stores it: in a chain of one root every version's root holds every
// path, so a prune took evaluations and map keys in the versions times the
// files, on every dataset, as #1891 did (14 s and 21 GiB at 400 versions).
// A chain whose versions all read their paths as the view does now records
// none, since kept holds each copy at the place its version gives it, and a
// chain of two roots records one entry per stored copy of a file the view
// holds that kept doesn't hold where its version places it (round 3): each
// of /a's copies, not v20's y.txt.
func TestDroppedPaths_KeptEntriesGrowWithTheStoredCopies(t *testing.T) {
	const n, files = 20, 30
	plan, dropped := planOf(t, chain2741(n, files, "/a", "/a"), 2)
	require.Len(t, plan.Prune, n-2)
	assert.Empty(t, dropped)
	assert.Empty(t, plan.keptEntries, "one root: kept holds each copy")

	vs := chain2741(n, files, "/a", "/b")
	plan, dropped = planOf(t, vs, 1)
	require.Len(t, plan.Prune, n-1)
	assert.Empty(t, dropped, "the kept view holds each copy")
	assert.Empty(t, plan.UnrecordedDrops(dropped))
	stored := 0
	for _, v := range vs {
		stored += len(v.Files)
	}
	assert.Len(t, plan.keptEntries, stored-1, "one entry per stored copy, not per version")
}

// BenchmarkDroppedPaths_OneRoot is a prune's DroppedPaths, keep-last 10, of
// 100 versions of a 5,000-file root, each after the first a changed copy of
// one file (#2741 review round 2).
func BenchmarkDroppedPaths_OneRoot(b *testing.B) { benchDropped2741(b, "/a") }

// BenchmarkDroppedPaths_TwoRoots is BenchmarkDroppedPaths_OneRoot with the
// newest version at another root (--allow-mixed-roots).
func BenchmarkDroppedPaths_TwoRoots(b *testing.B) { benchDropped2741(b, "/b") }

func benchDropped2741(b *testing.B, last string) {
	b.Helper()
	vs := chain2741(100, 5000, "/a", last)
	byID := map[string]*Manifest{}
	for _, v := range vs {
		byID[v.UploadID] = v
	}
	fetch := chainFetch(byID)
	ctx := context.Background()
	plan, err := PlanKeepLast(ctx, vs, 10, fetch)
	require.NoError(b, err)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := plan.DroppedPaths(ctx, fetch); err != nil {
			b.Fatal(err)
		}
	}
}

// TestDroppedPaths_ACopyIsMatchedAsTheViewPlacesIt pins #2741 review round
// 3. keptCopies matched a pruned copy to the files a kept view holds by
// their whole paths, and skipped a copy outside its own version's root.
// A compaction at /b holds /a/x.txt, an older root's file, at its whole
// path, and the newer version at /a that is kept alone stores x.txt, which
// the view places at x.txt: the prune named the compaction's copy dropped,
// and refused a prune that drops nothing. And under Windows roots that
// differ only in case, C:\Data\Sub and C:\data\sub, each version's x is
// one file, but the paths differ, so v1's copy matched no file v3's view,
// at C:\other, holds. A copy is matched now as the view places it.
func TestDroppedPaths_ACopyIsMatchedAsTheViewPlacesIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		vs   []*Manifest
		keep int
	}{
		{name: "a compaction's copy outside its root", keep: 1, vs: []*Manifest{
			recaseVersion(1, "", "/b", false, []FileEntry{fileEntry("/a/x.txt", "uploads/u1/files/d1x", 1), fileEntry("/b/y.txt", "uploads/u1/files/d1y", 1)}),
			recaseVersion(2, "u1", "/a", false, []FileEntry{fileEntry("/a/x.txt", "uploads/u2/files/d2x", 2)}),
		}},
		{name: "Windows roots that differ only in case", keep: 1, vs: []*Manifest{
			recaseVersion(1, "", `C:\Data\Sub`, true, []FileEntry{fileEntry(`C:\Data\Sub\x`, "uploads/u1/files/d1x", 1)}),
			recaseVersion(2, "u1", `C:\data\sub`, true, []FileEntry{fileEntry(`C:\data\sub\x`, "uploads/u2/files/d2x", 2)}),
			recaseVersion(3, "u2", `C:\other`, true, []FileEntry{fileEntry(`C:\other\y`, "uploads/u3/files/d3y", 3)}),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, dropped := planOf(t, tc.vs, tc.keep)
			require.Len(t, plan.Prune, len(tc.vs)-tc.keep)
			assert.Empty(t, dropped, "the kept view holds each file")
			assert.Empty(t, plan.UnrecordedDrops(dropped))
		})
	}

	// A copy of a file the view doesn't hold is still dropped: one the
	// newer version deleted, and, below a Windows root, on a source that
	// records keeping case, X.txt beside the x.txt the view holds.
	for _, tc := range []struct {
		name string
		vs   []*Manifest
		want string
	}{
		{name: "deleted", want: "/a/z.txt", vs: []*Manifest{
			recaseVersion(1, "", "/b", false, []FileEntry{fileEntry("/a/z.txt", "uploads/u1/files/d1z", 1), fileEntry("/b/y.txt", "uploads/u1/files/d1y", 1)}),
			recaseVersion(2, "u1", "/a", false, []FileEntry{fileEntry("/a/x.txt", "uploads/u2/files/d2x", 2)}, "/a/z.txt"),
		}},
		{name: "another case below the root", want: `C:\other\X.txt`, vs: []*Manifest{
			recaseVersion(1, "", `C:\other`, false, []FileEntry{fileEntry(`C:\other\X.txt`, "uploads/u1/files/d1X", 1)}),
			recaseVersion(2, "u1", `C:\other`, false, []FileEntry{fileEntry(`C:\other\x.txt`, "uploads/u2/files/d2x", 2)}, `C:\other\X.txt`),
			recaseVersion(3, "u2", `C:\b`, false, []FileEntry{fileEntry(`C:\b\y`, "uploads/u3/files/d3y", 3)}),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, dropped := planOf(t, tc.vs, 1)
			assert.Equal(t, []string{tc.want}, dropped)
		})
	}
}
