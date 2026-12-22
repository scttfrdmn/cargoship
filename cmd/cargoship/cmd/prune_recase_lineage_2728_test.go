package cmd

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// foldingVersion is syncVersion of a source that records whether it ignores
// case (#2703).
func foldingVersion(folds bool, n int, prev string, files []string, deleted ...string) *manifest.Manifest {
	m := syncVersion(n, prev, true, files, deleted...)
	m.SourceFoldsCase = &folds
	return m
}

// pruneDropsKeeping is pruneDrops with the versions alsoKeep names kept too,
// as prune keeps those a compaction that may still be undone builds on.
func pruneDropsKeeping(t *testing.T, vs []*manifest.Manifest, n int, alsoKeep ...string) string {
	t.Helper()
	byID := map[string]*manifest.Manifest{}
	for _, v := range vs {
		byID[v.UploadID] = v
	}
	fetch := func(_ context.Context, id string) (*manifest.Manifest, error) {
		if m, ok := byID[id]; ok {
			return m, nil
		}
		return nil, fmt.Errorf("no version %s", id)
	}
	plan, err := manifest.PlanKeepLast(context.Background(), vs, n, fetch, alsoKeep...)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, droppedFiles(context.Background(), &out, plan, fetch, false))
	return out.String()
}

// TestDroppedFiles_ANameKeptOnlyInAnotherCaseOutsideTheChainIsDropped pins
// #2728's review of #2703's prune half. A pruned file was counted kept when
// any kept view held its place under another case, from a version that
// records that its source ignores case. The merge hides the old name only
// in the chain that renamed it, under a newer version, so a kept version
// that doesn't build on the pruned one holds another file, and the pruned
// one is its only copy: the prune dropped it, and named nothing.
func TestDroppedFiles_ANameKeptOnlyInAnotherCaseOutsideTheChainIsDropped(t *testing.T) {
	t.Run("a kept version on another fork", func(t *testing.T) {
		out := pruneDropsKeeping(t, []*manifest.Manifest{
			foldingVersion(true, 1, "", []string{"x.txt"}),
			foldingVersion(true, 2, "u1", []string{"a.txt"}), // one fork
			foldingVersion(true, 3, "u1", []string{"A.txt"}), // the other, kept
		}, 1)
		assert.Contains(t, out, "Drop: 1 file(s)")
		assert.Contains(t, out, "a.txt")
	})
	t.Run("a version kept beside the pruned one", func(t *testing.T) {
		out := pruneDropsKeeping(t, []*manifest.Manifest{
			foldingVersion(true, 1, "", []string{"A.txt"}), // kept through alsoKeep
			foldingVersion(true, 2, "u1", []string{"a.txt"}),
			foldingVersion(true, 3, "u2", nil, "a.txt"),
		}, 1, "u1")
		assert.Contains(t, out, "Drop: 1 file(s)")
		assert.Contains(t, out, "a.txt")
	})
	t.Run("a compaction whose answer is its newest version's", func(t *testing.T) {
		// v1 and v2 were written before the scan recorded an answer, so the
		// view takes v3's.
		v1, v2 := syncVersion(1, "", true, []string{"x.txt"}), syncVersion(2, "u1", true, []string{"A.txt"})
		v3 := foldingVersion(true, 3, "u2", []string{"y.txt"})
		c := *manifest.MergeChain([]*manifest.Manifest{v3, v2, v1}) // as a prune compacts v3
		c.PreviousManifestID = ""
		require.NotNil(t, c.SourceFoldsCase)
		require.True(t, *c.SourceFoldsCase)
		out := pruneDropsKeeping(t, []*manifest.Manifest{
			&c,
			foldingVersion(false, 4, "", []string{"a.txt"}), // another agent's full version
			foldingVersion(true, 5, "u3", []string{"z.txt"}),
		}, 1)
		assert.Contains(t, out, "Drop: 1 file(s)")
		assert.Contains(t, out, "a.txt")
	})
	t.Run("the version that renamed it, in the chain, keeps it", func(t *testing.T) {
		out := pruneDropsKeeping(t, []*manifest.Manifest{
			foldingVersion(true, 1, "", []string{"a.txt", "x.txt"}),
			foldingVersion(true, 2, "u1", []string{"A.txt"}),
		}, 1)
		assert.NotContains(t, out, "Drop:")
	})
}
