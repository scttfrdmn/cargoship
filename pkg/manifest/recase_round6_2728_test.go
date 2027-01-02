package manifest

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pathsOfView is the paths of the stored entries of eff, in order.
func pathsOfView(eff *Manifest) []string {
	out := []string{}
	for _, f := range eff.Files {
		if f.S3Key != "" {
			out = append(out, f.Path)
		}
	}
	slices.Sort(out)
	return out
}

// TestMergeView_HoldsTheEntriesTheRenameRuleCounts pins #2728's review
// round 6, finding 1, and #2747. The rule for a file renamed only in case
// counts every entry at a place, stored or not (round 5), but a merged view
// held only the stored ones. v1, on a source that keeps case, stores a.txt
// and records A.txt with no S3Key; v2 and v3, on one that ignores case,
// store b and A.txt. The chain holds two files at the place before v3 and
// keeps a.txt, but over the view of v1 and v2, as a fleet writer's manifest
// cache saves it and as a prune compacts it, which held a.txt alone, v3
// renamed it. The view now holds A.txt with no S3Key, and a merge over it is
// the merge of the chain. Round 7: apart from its files (UnstoredFiles), so
// a reader of the view alone, as of a compaction, finds what a reader of the
// chain does.
func TestMergeView_HoldsTheEntriesTheRenameRuleCounts(t *testing.T) {
	v1 := recaseVersion(1, "", "/src", false, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1), {Path: "/src/A.txt", Size: 1}})
	v2 := recaseVersion(2, "u1", "/src", true, []FileEntry{fileEntry("/src/b", "uploads/u2/files/d2b", 2)})
	v3 := recaseVersion(3, "u2", "/src", true, []FileEntry{fileEntry("/src/A.txt", "uploads/u3/files/d3a", 3)})
	want := []string{"/src/A.txt", "/src/a.txt", "/src/b"}
	require.Equal(t, want, pathsOfView(MergeChain([]*Manifest{v3, v2, v1})), "the chain keeps a.txt")

	view := MergeView([]*Manifest{v2, v1})
	i := slices.IndexFunc(view.UnstoredFiles, func(f FileEntry) bool { return f.Path == "/src/A.txt" })
	require.GreaterOrEqual(t, i, 0, "the view holds A.txt: %v", view.UnstoredFiles)
	assert.Empty(t, view.UnstoredFiles[i].S3Key, "with no S3Key")
	assert.Len(t, view.UnstoredFiles, 1)
	assert.Equal(t, MergeChain([]*Manifest{v2, v1}).Files, view.Files,
		"its files are MergeChain's, which a restore reads, with no entry with no S3Key")

	cached := roundTrip(view)
	assert.Equal(t, want, pathsOfView(MergeChain([]*Manifest{v3, cached})), "over the cached view")
	compacted := asModelCompaction(view)
	assert.Equal(t, want, pathsOfView(MergeChain([]*Manifest{v3, compacted})), "over the compaction")

	// #2747: the compaction keeps the record, so the version after it isn't
	// a rename of a.txt, and a prune that keeps it drops nothing.
	chain := withUnstored([]*Manifest{v3, compacted})
	key, _ := mergeKeys(chain)
	j := slices.IndexFunc(compacted.Files, func(f FileEntry) bool { return f.Path == "/src/a.txt" })
	_, renamed := newRecaseLedger(chain, key, false).renamed(1, j)
	assert.False(t, renamed, "v3 renamed none of the compaction's files")
	_, dropped := planOf(t, []*Manifest{compacted, v3}, 1)
	assert.Empty(t, dropped, "v3's view keeps a.txt")
}

// TestMergeChain_ARenameDecidesItsPlace pins #2728's review round 6,
// finding 2. A rename hid the newest entry at a place without deciding it,
// so an older entry there that the ledger couldn't compare was taken: of a
// version that records no root, as here, or another, or outside its root.
// HEAD held a.txt with v1's bytes beside A.txt. The rename decides the
// place now, the older entry is told to the prune as renamed too, and a
// tombstone between them ends that: the older one is another file.
func TestMergeChain_ARenameDecidesItsPlace(t *testing.T) {
	v1 := recaseVersion(1, "", "", false, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1)})
	v2 := recaseVersion(2, "u1", "/src", false, []FileEntry{fileEntry("/src/a.txt", "uploads/u2/files/d2a", 2)})
	v3 := recaseVersion(3, "u2", "/src", true, []FileEntry{fileEntry("/src/A.txt", "uploads/u3/files/d3a", 3)})
	chain := []*Manifest{v3, v2, v1}
	var hid []entryAt
	eff := mergeChain(chain, func(depth, i int, succ entryAt) {
		assert.Equal(t, entryAt{0, 0}, succ, "renamed to v3's A.txt")
		hid = append(hid, entryAt{depth, i})
	}, false)
	assert.Equal(t, []string{"/src/A.txt"}, pathsOfView(eff), "no older bytes at the old name")
	assert.Equal(t, []entryAt{{1, 0}, {2, 0}}, hid, "both of the file's entries renamed")
	_, dropped := planOf(t, []*Manifest{v1, v2, v3}, 1)
	assert.Empty(t, dropped)

	deleted := []*Manifest{
		recaseVersion(1, "", "", false, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1)}),
		recaseVersion(2, "u1", "/src", false, nil, "/src/a.txt"),
		recaseVersion(3, "u2", "/src", false, []FileEntry{fileEntry("/src/a.txt", "uploads/u3/files/d3a", 3)}),
		recaseVersion(4, "u3", "/src", true, []FileEntry{fileEntry("/src/A.txt", "uploads/u4/files/d4a", 4)}),
	}
	chain = slices.Clone(deleted)
	slices.Reverse(chain)
	hid = nil
	eff = mergeChain(chain, func(depth, i int, _ entryAt) { hid = append(hid, entryAt{depth, i}) }, false)
	assert.Equal(t, []string{"/src/A.txt"}, pathsOfView(eff))
	assert.Equal(t, []entryAt{{1, 0}}, hid, "only v3's a.txt was renamed; v1's was deleted first")
	_, dropped = planOf(t, deleted, 1)
	assert.Equal(t, []string{"/src/a.txt"}, dropped, "v1's file, deleted, leaves the backup")
}

// TestMergeChain_ARenameUnderAUNCRoot pins #2728's review round 6, finding
// 3: the ledger cleaned a root with path.Clean, which makes a UNC root's two
// leading slashes one, so no path of a UNC source was under its root, and a
// rename only in case there kept both names, as #2703 reported. A Windows
// writer has recorded a UNC root as //srv/share since v0.45.0, and as
// \\srv\share before.
func TestMergeChain_ARenameUnderAUNCRoot(t *testing.T) {
	for _, tc := range []struct{ name, root, sep string }{
		{"since v0.45.0", "//srv/share", "/"},
		{"before v0.45.0", `\\srv\share`, `\`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v1 := recaseVersion(1, "", tc.root, true, []FileEntry{fileEntry(tc.root+tc.sep+"a.txt", "uploads/u1/files/d1a", 1)})
			v2 := recaseVersion(2, "u1", tc.root, true, []FileEntry{fileEntry(tc.root+tc.sep+"A.txt", "uploads/u2/files/d2a", 2)})
			assert.Equal(t, []string{tc.root + tc.sep + "A.txt"}, pathsOfView(MergeChain([]*Manifest{v2, v1})))
			_, dropped := planOf(t, []*Manifest{v1, v2}, 1)
			assert.Empty(t, dropped)
		})
	}
}

// TestMergeChain_ARenameRestsOnTheRenamingVersionsRoot pins #2728's review
// round 6: the root of the version that recorded the older spelling took
// part, but a merged view records its newest version's root for every
// entry, so the merge over it and the merge of the chain disagreed. Only the
// renaming version's root counts now: its source is the one that ignores
// case, below that root. A version that records no root proves nothing.
func TestMergeChain_ARenameRestsOnTheRenamingVersionsRoot(t *testing.T) {
	for _, tc := range []struct {
		name             string
		oldRoot, newRoot string
		old, renamed     string
		want             []string
	}{
		{"an older version at a root above", "/", "/src", "/src/a.txt", "/src/A.txt", []string{"/src/A.txt"}},
		{"an older version that records no root", "", "/src", "/src/a.txt", "/src/A.txt", []string{"/src/A.txt"}},
		{"a renaming version at a root above", "/src", "/", "/src/a.txt", "/src/A.txt", []string{"/src/A.txt"}},
		// Round 3, still: /Data/a.txt isn't under /data.
		{"another directory but for case", "/Data", "/data", "/Data/a.txt", "/data/A.txt", []string{"/Data/a.txt", "/data/A.txt"}},
		{"a renaming version that records no root", "/src", "", "/src/a.txt", "/src/A.txt", []string{"/src/A.txt", "/src/a.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v1 := recaseVersion(1, "", tc.oldRoot, false, []FileEntry{fileEntry(tc.old, "uploads/u1/files/d1a", 1)})
			v2 := recaseVersion(2, "u1", tc.newRoot, true, []FileEntry{fileEntry(tc.renamed, "uploads/u2/files/d2a", 2)})
			assert.Equal(t, tc.want, pathsOfView(MergeChain([]*Manifest{v2, v1})))
			assert.Equal(t, tc.want, pathsOfView(MergeChain([]*Manifest{v2, roundTrip(MergeView([]*Manifest{v1}))})),
				"over a view of v1")
		})
	}
}

// TestMergeView_KeepsWhatTheRuleCounts pins #2728's review round 7. A view
// keeps apart from its files (UnstoredFiles) each entry with no S3Key the
// rule for a rename only in case counts at the end of the chain, also one
// the merge drops from the view's files: one its own version also records
// deleted, which a version recording a file both ways, as #1004's separator
// mismatch did, may hold, and one at a place a newer version's directory
// hides, as #2195's state holds. Keeping only what the merge keeps, the
// merge over the view counted one file fewer at the place than the merge
// of the chain, and proved a rename of the other there that the chain
// refuses: HEAD lost a.txt, or D, and a prune deleted its last copy. No
// reader lists the entries kept, as the merge of the chain drops them.
func TestMergeView_KeepsWhatTheRuleCounts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		v1, v2, v3 *Manifest
		kept       string // the entry the view keeps
		want       []string
	}{{
		name: "an entry its version also records deleted",
		v1: recaseVersion(1, "", "/src", false, []FileEntry{fileEntry("/src/a.txt", "uploads/u1/files/d1a", 1), {Path: "/src/A.txt", Size: 1}},
			"/src/A.txt"),
		v2:   recaseVersion(2, "u1", "/src", true, []FileEntry{fileEntry("/src/b", "uploads/u2/files/d2b", 2)}),
		v3:   recaseVersion(3, "u2", "/src", true, []FileEntry{fileEntry("/src/A.txt", "uploads/u3/files/d3a", 3)}),
		kept: "/src/A.txt",
		want: []string{"/src/A.txt", "/src/a.txt", "/src/b"},
	}, {
		name: "an entry at a place a newer version's directory hides",
		v1:   recaseVersion(1, "", "/src", false, []FileEntry{fileEntry("/src/D", "uploads/u1/files/d1D", 1), {Path: "/src/d", Size: 1}}),
		v2:   recaseVersion(2, "u1", "/src", false, []FileEntry{fileEntry("/src/d/y", "uploads/u2/files/d2y", 2)}),
		v3:   recaseVersion(3, "u2", "/src", true, []FileEntry{fileEntry("/src/d", "uploads/u3/files/d3d", 3)}),
		kept: "/src/d",
		want: []string{"/src/D", "/src/d"},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, pathsOfView(MergeChain([]*Manifest{tc.v3, tc.v2, tc.v1})), "the merge of the chain")
			view := MergeView([]*Manifest{tc.v2, tc.v1})
			assert.Equal(t, MergeChain([]*Manifest{tc.v2, tc.v1}).Files, view.Files, "the view's files are MergeChain's")
			assert.True(t, slices.ContainsFunc(view.UnstoredFiles, func(f FileEntry) bool { return f.Path == tc.kept }),
				"the view keeps %s for the rule: %v", tc.kept, view.UnstoredFiles)
			assert.Equal(t, tc.want, pathsOfView(MergeChain([]*Manifest{tc.v3, roundTrip(view)})), "over the cached view")
			compacted := asModelCompaction(view)
			assert.Equal(t, tc.want, pathsOfView(MergeChain([]*Manifest{tc.v3, compacted})), "over the compaction")
			v3 := *tc.v3
			v3.PreviousManifestID = compacted.UploadID
			_, dropped := planOf(t, []*Manifest{compacted, &v3}, 1)
			_, chainDropped := planOf(t, []*Manifest{tc.v1, tc.v2, tc.v3}, 1)
			assert.Equal(t, chainDropped, dropped, "a prune over the compaction drops what one over the chain does")
		})
	}
}
