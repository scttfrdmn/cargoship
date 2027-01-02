package manifest

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPrune_ACompactionKeepsWhatTheChainKeeps pins #2789. #2728's rule
// proves a rename only in case from each entry of the versions before the
// renaming one, but not from #2195's type hides. v1, on a source that keeps
// case, stores a.txt and A.txt. v2 stores A.txt/f, so A.txt became a
// directory and its file is hidden. v3, on a source that ignores case,
// stores A.TXT. The chain counts two files at the place before v3, so it
// keeps a.txt beside A.TXT, and a prune of v1 names no drop. But the prune
// compacts v2, and the merge over the compaction counts one file there and
// takes A.TXT for a.txt renamed: HEAD lost a.txt, and nothing named it. A
// prune now either names a.txt dropped or keeps it in HEAD.
func TestPrune_ACompactionKeepsWhatTheChainKeeps(t *testing.T) {
	v1 := recaseVersion(1, "", "/s", false, []FileEntry{fileEntry("/s/a.txt", "uploads/u1/files/d1a", 1), fileEntry("/s/A.txt", "uploads/u1/files/d1A", 1)})
	v2 := recaseVersion(2, "u1", "/s", false, []FileEntry{fileEntry("/s/A.txt/f", "uploads/u2/files/d2f", 2)})
	v3 := recaseVersion(3, "u2", "/s", true, []FileEntry{fileEntry("/s/A.TXT", "uploads/u3/files/d3A", 3)})
	plan, dropped := planOf(t, []*Manifest{v1, v2, v3}, 2)
	require.Equal(t, []string{"u1"}, ids(plan.Prune))
	require.Equal(t, []string{"u2"}, plan.CompactIDs)

	// As the prune compacts v2 (compactVersion): its view, on no version.
	comp := MergeView([]*Manifest{v2, v1})
	comp.PreviousManifestID = ""
	head := filePaths2741(MergeChain([]*Manifest{v3, comp}))
	before := filePaths2741(MergeChain([]*Manifest{v3, v2, v1}))
	require.Contains(t, before, "/s/a.txt", "the chain keeps a.txt")
	assert.True(t, slices.Contains(dropped, "/s/a.txt") || slices.Contains(head, "/s/a.txt"),
		"HEAD after the prune is %v, and the prune named %v dropped", head, dropped)
}

// TestMergeView_RecordsEachTypeHiddenPathOnce pins the shape of #2789's
// records: one for each path a type hide took out, a split file's parts and
// a path two versions stored once each, none for a path the view holds,
// and each one a reader takes back.
func TestMergeView_RecordsEachTypeHiddenPathOnce(t *testing.T) {
	split := func(path, key string, parts int) []FileEntry {
		var out []FileEntry
		for i := range parts {
			out = append(out, FileEntry{Path: path, S3Key: key, Size: 1, PartIndex: i + 1, TotalParts: parts})
		}
		return out
	}
	v0 := recaseVersion(0, "", "/s", false, []FileEntry{fileEntry("/s/A.txt", "uploads/u0/files/d0A", 1), fileEntry("/s/b.txt", "uploads/u0/files/d0b", 1)})
	v1 := recaseVersion(1, "u0", "/s", false, append(split("/s/A.txt", "uploads/u1/files/d1A", 2), fileEntry("/s/a.txt", "uploads/u1/files/d1a", 1)))
	v2 := recaseVersion(2, "u1", "/s", false, []FileEntry{fileEntry("/s/A.txt/f", "uploads/u2/files/d2f", 2), fileEntry("/s/b.txt/g", "uploads/u2/files/d2g", 2)})
	view := MergeView([]*Manifest{v2, v1, v0})
	assert.ElementsMatch(t, []string{"/s/A.txt/f", "/s/a.txt", "/s/b.txt/g"}, filePaths2741(view))
	var recorded []string
	for _, f := range view.UnstoredFiles {
		assert.Empty(t, f.S3Key)
		recorded = append(recorded, f.Path)
	}
	assert.ElementsMatch(t, []string{"/s/A.txt", "/s/b.txt"}, recorded, "each type-hidden path once")

	data, err := view.ToJSON()
	require.NoError(t, err)
	back, err := FromJSON(data)
	require.NoError(t, err, "a reader takes the records back")
	assert.Len(t, back.UnstoredFiles, 2)
}

// BenchmarkMergeView_OneTypeHide20k is MergeView of a 20,000-file version
// and a newer one whose file A.txt/f hides its A.txt (#2789 review round 1).
func BenchmarkMergeView_OneTypeHide20k(b *testing.B) {
	files := make([]FileEntry, 0, 20001)
	for i := range 20000 {
		files = append(files, fileEntry(fmt.Sprintf("/s/d%d/f%d", i%100, i), fmt.Sprintf("k%d", i), 1))
	}
	files = append(files, fileEntry("/s/A.txt", "kA", 1))
	v1 := recaseVersion(1, "", "/s", false, files)
	v2 := recaseVersion(2, "u1", "/s", false, []FileEntry{fileEntry("/s/A.txt/f", "k2", 2)})
	chain := []*Manifest{v2, v1}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		MergeView(chain)
	}
}

// TestPrune_ATypeHiddenFileANewerVersionRenamesBesideIsKept pins #2809
// review round 1, 1. A view recorded a type-hidden file only where it held a
// file at its place under another case, but that file can come in a version
// newer than the view. v1, on a source that keeps case, stores A.txt; v2
// stores A.txt/f, which hides it; v3, keeping case, stores a.txt; v4, on a
// source that ignores case, stores A.TXT. The chain counts two files at the
// place before v4 and keeps a.txt. A prune of v1 compacted v2 with no
// record, and [v4, v3, compaction] took A.TXT for a.txt renamed: HEAD lost
// a.txt, and nothing named it. A fleet writer's cache, which merges each
// version over its view of the one before (MergeView), did the same. A view
// records each type-hidden path now.
func TestPrune_ATypeHiddenFileANewerVersionRenamesBesideIsKept(t *testing.T) {
	v1 := recaseVersion(1, "", "/s", false, []FileEntry{fileEntry("/s/A.txt", "uploads/u1/files/d1A", 1)})
	v2 := recaseVersion(2, "u1", "/s", false, []FileEntry{fileEntry("/s/A.txt/f", "uploads/u2/files/d2f", 2)})
	v3 := recaseVersion(3, "u2", "/s", false, []FileEntry{fileEntry("/s/a.txt", "uploads/u3/files/d3a", 3)})
	v4 := recaseVersion(4, "u3", "/s", true, []FileEntry{fileEntry("/s/A.TXT", "uploads/u4/files/d4A", 4)})
	require.Contains(t, filePaths2741(MergeChain([]*Manifest{v4, v3, v2, v1})), "/s/a.txt", "the chain keeps a.txt")

	t.Run("a prune's compaction", func(t *testing.T) {
		plan, dropped := planOf(t, []*Manifest{v1, v2, v3, v4}, 3)
		require.Equal(t, []string{"u1"}, ids(plan.Prune))
		require.Equal(t, []string{"u2"}, plan.CompactIDs)
		comp := MergeView([]*Manifest{v2, v1})
		comp.PreviousManifestID = ""
		head := filePaths2741(MergeChain([]*Manifest{v4, v3, comp}))
		assert.True(t, slices.Contains(dropped, "/s/a.txt") || slices.Contains(head, "/s/a.txt"),
			"HEAD after the prune is %v, and the prune named %v dropped", head, dropped)
	})
	t.Run("a fleet writer's cache", func(t *testing.T) {
		view := MergeView([]*Manifest{v2, v1})
		view = MergeView([]*Manifest{v3, view})
		assert.Contains(t, filePaths2741(MergeChain([]*Manifest{v4, view})), "/s/a.txt")
	})
}

// TestPrune_ATypeHiddenFileTheChainRenamedIsNotRecorded pins #2809 review
// round 2. A view recorded each entry a type hide took out, the ones the
// recase ledger had already taken as renamed too. v1, on a source that
// keeps case, stores A.txt; v2, on one that ignores case, stores a.TXT,
// which renames it; v3, keeping case, stores A.txt/f, which hides v1's
// A.txt; v4, ignoring case, stores A.TXT, which renames a.TXT again. The
// chain proves both renames, and HEAD holds A.TXT alone. A view of v1 to v3
// recorded A.txt beside a.TXT, two files at the place before v4, so the
// merge over it proved nothing and kept a stale a.TXT beside A.TXT. A view
// records only an entry the ledger holds at the end of its chain now.
func TestPrune_ATypeHiddenFileTheChainRenamedIsNotRecorded(t *testing.T) {
	v1 := recaseVersion(1, "", "/s", false, []FileEntry{fileEntry("/s/A.txt", "uploads/u1/files/d1A", 1)})
	v2 := recaseVersion(2, "u1", "/s", true, []FileEntry{fileEntry("/s/a.TXT", "uploads/u2/files/d2a", 2)})
	v3 := recaseVersion(3, "u2", "/s", false, []FileEntry{fileEntry("/s/A.txt/f", "uploads/u3/files/d3f", 3)})
	v4 := recaseVersion(4, "u3", "/s", true, []FileEntry{fileEntry("/s/A.TXT", "uploads/u4/files/d4A", 4)})
	chain := filePaths2741(MergeChain([]*Manifest{v4, v3, v2, v1}))
	require.Equal(t, []string{"/s/A.TXT"}, chain, "the chain proves both renames")

	t.Run("a prune's compaction", func(t *testing.T) {
		plan, _ := planOf(t, []*Manifest{v1, v2, v3, v4}, 2)
		require.Equal(t, []string{"u2", "u1"}, ids(plan.Prune))
		require.Equal(t, []string{"u3"}, plan.CompactIDs)
		comp := MergeView([]*Manifest{v3, v2, v1})
		comp.PreviousManifestID = ""
		assert.Equal(t, chain, filePaths2741(MergeChain([]*Manifest{v4, comp})))
	})
	t.Run("a fleet writer's cache", func(t *testing.T) {
		view := MergeView([]*Manifest{v3, v2, v1})
		assert.Equal(t, chain, filePaths2741(MergeChain([]*Manifest{v4, view})))
	})
}
