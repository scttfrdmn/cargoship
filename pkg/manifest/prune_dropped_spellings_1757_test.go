package manifest

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// datasetVersion returns version n of dataset u1, upload u<n>, building on
// prev ("" for a full version) and recording td as whether its sync tracks
// deletes.
func datasetVersion(n int, prev string, td *bool, files []FileEntry, deleted ...string) *Manifest {
	return &Manifest{UploadID: "u" + strconv.Itoa(n), DatasetID: "u1", VersionOrdinal: n,
		PreviousManifestID: prev, TrackDeletes: td, Files: files, DeletedPaths: deleted}
}

// planOf plans keep-last n of vs, and returns the plan and the paths it
// drops.
func planOf(t *testing.T, vs []*Manifest, n int) (*PrunePlan, []string) {
	t.Helper()
	byID := map[string]*Manifest{}
	for _, v := range vs {
		byID[v.UploadID] = v
	}
	fetch := chainFetch(byID)
	plan, err := PlanKeepLast(context.Background(), vs, n, fetch)
	require.NoError(t, err)
	dropped, err := plan.DroppedPaths(context.Background(), fetch)
	require.NoError(t, err)
	return plan, dropped
}

// TestDroppedPaths_PathSpellings: a path recorded with the OS separator in
// one version and with slashes in another is one path, as MergeChain reads
// them (#1004), so a kept version holding either spelling keeps it (#1757
// review). Only Windows has two spellings, and the Windows smoke lane runs
// -short tests.
func TestDroppedPaths_PathSpellings(t *testing.T) {
	native := filepath.FromSlash("d/a")
	for _, c := range []struct{ old, kept string }{{native, "d/a"}, {"d/a", native}} {
		v1 := datasetVersion(1, "", tracked(false), []FileEntry{fileEntry(c.old, "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)})
		v2 := datasetVersion(2, "", tracked(false), []FileEntry{fileEntry(c.kept, "uploads/u2/files/d2a", 2), fileEntry("b", "uploads/u2/files/d2b", 2)})
		_, dropped := planOf(t, []*Manifest{v1, v2}, 1)
		assert.Empty(t, dropped, "%q in v1 is %q in v2", c.old, c.kept)
	}
}
