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
	v1 := recaseVersion(1, "", "/s", false, []FileEntry{fileEntry("/s/a.txt", "d1a", 1), fileEntry("/s/A.txt", "d1A", 1)})
	v2 := recaseVersion(2, "u1", "/s", false, []FileEntry{fileEntry("/s/A.txt/f", "d2f", 2)})
	v3 := recaseVersion(3, "u2", "/s", true, []FileEntry{fileEntry("/s/A.TXT", "d3A", 3)})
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

// TestMergeView_RecordsATypeHiddenFileOnlyBesideAHeldOne pins the bounds of
// #2789's records. A view records a type-hidden file only where it holds a
// file at its place under another case, since only there can a later merge
// over the view prove a rename that the chain doesn't; it records a split
// file once; and the record is one a reader takes back.
func TestMergeView_RecordsATypeHiddenFileOnlyBesideAHeldOne(t *testing.T) {
	split := func(path, key string, parts int) []FileEntry {
		var out []FileEntry
		for i := range parts {
			out = append(out, FileEntry{Path: path, S3Key: key, Size: 1, PartIndex: i + 1, TotalParts: parts})
		}
		return out
	}
	v1 := recaseVersion(1, "", "/s", false, append(split("/s/A.txt", "d1A", 2), fileEntry("/s/a.txt", "d1a", 1)))
	v2 := recaseVersion(2, "u1", "/s", false, []FileEntry{fileEntry("/s/A.txt/f", "d2f", 2)})
	view := MergeView([]*Manifest{v2, v1})
	require.Len(t, view.UnstoredFiles, 1, "the split file once")
	assert.Equal(t, "/s/A.txt", view.UnstoredFiles[0].Path)
	assert.Empty(t, view.UnstoredFiles[0].S3Key)
	assert.ElementsMatch(t, []string{"/s/A.txt/f", "/s/a.txt"}, filePaths2741(view))

	data, err := view.ToJSON()
	require.NoError(t, err)
	back, err := FromJSON(data)
	require.NoError(t, err, "a reader takes the record back")
	assert.Len(t, back.UnstoredFiles, 1)

	// No file at its place under another case: nothing to record.
	alone := recaseVersion(1, "", "/s", false, []FileEntry{fileEntry("/s/A.txt", "d1A", 1), fileEntry("/s/b.txt", "d1b", 1)})
	assert.Empty(t, MergeView([]*Manifest{v2, alone}).UnstoredFiles)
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
