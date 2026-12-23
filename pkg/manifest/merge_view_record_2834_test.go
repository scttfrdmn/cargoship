package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMergeView_AViewOfAViewRecordsWhatTheViewOfTheChainRecords pins #2834:
// a view whose newest version records nothing about case, as each written
// before v0.54.0 does, records that its source keeps case when it holds a
// file of a version that records so (#2297 review round 3). It recorded
// nothing, so a view over it counted no version that keeps case: v1, whose
// scan found cs/dir beside cs/Dir/x and recorded false; v2, written before
// v0.54.0; a prune compacted them, and v3, whose source ignores case, synced
// over the compaction. HEAD recorded true, where the merge of the chain
// records false, and verify failed v1's pair, which the uncompacted chain
// passes.
func TestMergeView_AViewOfAViewRecordsWhatTheViewOfTheChainRecords(t *testing.T) {
	keeps, ignores := false, true
	v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("/d/cs/dir", "d1", 1), fileEntry("/d/cs/Dir/x", "d1x", 1)})
	v1.SourcePath, v1.SourceFoldsCase = "/d", &keeps
	v2 := datasetVersion(2, "u1", tracked(true), []FileEntry{fileEntry("/d/b", "d2", 2)})
	v2.SourcePath = "/d"
	v3 := datasetVersion(3, "u2", tracked(true), []FileEntry{fileEntry("/d/c", "d3", 3)})
	v3.SourcePath, v3.SourceFoldsCase = "/d", &ignores
	verifies := func(m *Manifest) bool {
		res := &ValidationResult{}
		CheckPathTypes(res, m)
		return res.Checks["path-types"]
	}
	require.True(t, verifies(MergeChain([]*Manifest{v3, v2, v1})), "verify of the chain")

	inner := MergeView([]*Manifest{v2, v1})
	assert.Equal(t, &keeps, inner.SourceFoldsCase, "a view holding v1's entries records v1's answer")
	assert.Equal(t, MergeView([]*Manifest{v3, v2, v1}).SourceFoldsCase, MergeView([]*Manifest{v3, inner}).SourceFoldsCase,
		"a fleet writer's cache over its cache")

	plan, _ := planOf(t, []*Manifest{v1, v2, v3}, 2)
	require.Equal(t, []string{"u2"}, plan.CompactIDs)
	comp := MergeView([]*Manifest{v2, v1})
	comp.PreviousManifestID = ""
	assert.True(t, verifies(MergeChain([]*Manifest{v3, comp})), "verify of HEAD after a prune compacted v1 and v2")
}
