package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// modeVersion is a version of dataset "u1" with one file, of its own name. A
// chunked version stores it in the chunk at key, and a direct one at key.
func modeVersion(id string, ordinal int, parent, key string, chunked bool) *Manifest {
	m := &Manifest{UploadID: id, DatasetID: "u1", VersionOrdinal: ordinal, PreviousManifestID: parent,
		Files: []FileEntry{fileEntry("file-"+id, key, int64(ordinal))}}
	if chunked {
		m.Chunks = []ChunkEntry{{S3Key: key}}
	}
	return m
}

// TestPlanKeepLast_PrunesWholeVersionsOfAnotherMode pins #1817. Prune refused
// every dataset whose versions mixed direct and chunked modes, for good,
// though only compaction merges versions (MergeChain assumes one mode). A
// kept range that starts at a full version compacts nothing, and deleting
// whole older versions is safe whatever their mode.
func TestPlanKeepLast_PrunesWholeVersionsOfAnotherMode(t *testing.T) {
	for _, c := range []struct {
		name     string
		versions []*Manifest
		keep     int
		kept     []string
		compact  []string
		prunable []string
	}{
		{
			name: "direct v1, then a chunked full version v2 (the issue's pin)",
			versions: []*Manifest{
				modeVersion("u1", 1, "", "d1", false),
				modeVersion("u2", 2, "", "k2", true),
			},
			keep: 1, kept: []string{"u2"}, prunable: []string{"d1"},
		},
		{
			name: "chunked v1, then a direct full version v2",
			versions: []*Manifest{
				modeVersion("u1", 1, "", "k1", true),
				modeVersion("u2", 2, "", "d2", false),
			},
			keep: 1, kept: []string{"u2"}, prunable: []string{"k1"},
		},
		{
			name: "a compaction back to a full version of one mode",
			versions: []*Manifest{
				modeVersion("u1", 1, "", "d1", false),
				modeVersion("u2", 2, "", "k2", true),
				modeVersion("u3", 3, "u2", "k3", true),
				modeVersion("u4", 4, "u3", "k4", true),
			},
			keep: 2, kept: []string{"u4", "u3"}, compact: []string{"u3"}, prunable: []string{"d1"},
		},
		{
			name: "every version kept",
			versions: []*Manifest{
				modeVersion("u1", 1, "", "d1", false),
				modeVersion("u2", 2, "u1", "k2", true),
			},
			keep: 2, kept: []string{"u2", "u1"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := map[string]*Manifest{}
			for _, m := range c.versions {
				store[m.UploadID] = m
			}
			plan, err := PlanKeepLast(context.Background(), c.versions, c.keep, chainFetch(store))
			require.NoError(t, err, "no chain prune compacts mixes modes")
			assert.Equal(t, c.kept, ids(plan.Keep))
			assert.Equal(t, c.compact, plan.CompactIDs)
			assert.Equal(t, c.prunable, plan.PrunableObjectKeys())
		})
	}
}

// TestPlanKeepLast_RefusesACompactionThatMixesModes pins the half of #1817
// that stays: a kept version prune must compact is merged with the versions
// back to its full version, so a chain of them that mixes modes is still
// refused. The refusal names the version and the chain's full version, and
// the --keep-last that keeps it.
func TestPlanKeepLast_RefusesACompactionThatMixesModes(t *testing.T) {
	v1 := modeVersion("u1", 1, "", "d1", false)
	v2 := modeVersion("u2", 2, "", "d2", false)
	v3 := modeVersion("u3", 3, "u2", "k3", true)
	v4 := modeVersion("u4", 4, "u3", "k4", true)
	all := []*Manifest{v1, v2, v3, v4}
	fetch := chainFetch(map[string]*Manifest{"u1": v1, "u2": v2, "u3": v3, "u4": v4})

	_, err := PlanKeepLast(context.Background(), all, 2, fetch)
	require.Error(t, err, "v3 is compacted with v2, of another mode")
	msg := err.Error()
	for _, want := range []string{
		"compact version 3 (upload u3)",
		"full version 2 (upload u2)",
		"version 2 (upload u2) is direct, version 3 (upload u3) is chunked",
		"--keep-last 3",
		"fully restorable",
	} {
		assert.Contains(t, msg, want)
	}
	assert.NotContains(t, msg, "upload u1", "v1 is a whole version prune deletes")

	plan, err := PlanKeepLast(context.Background(), all, 3, fetch)
	require.NoError(t, err, "the --keep-last 3 the refusal names compacts nothing")
	assert.Empty(t, plan.CompactIDs)
	assert.Equal(t, []string{"d1"}, plan.PrunableObjectKeys())
}

// TestPlanKeepLast_KeepsEveryObjectOfAMixedKeptView pins the other side of
// #1817. A kept version whose chain mixes modes, and that prune doesn't
// compact, now gets a plan, so its effective view must protect every object
// it reads. objectKeysOf takes a view that has chunks for an all-chunked one,
// so it left out its direct files' objects: here v1 names one of v3's, and
// the plan deleted it.
func TestPlanKeepLast_KeepsEveryObjectOfAMixedKeptView(t *testing.T) {
	v1 := modeVersion("u1", 1, "", "d1", false)
	v1.Files = append(v1.Files, fileEntry("shared", "d3", 1))
	v2 := modeVersion("u2", 2, "", "k2", true)
	v3 := modeVersion("u3", 3, "u2", "d3", false)
	v4 := modeVersion("u4", 4, "u3", "k4", true)
	fetch := chainFetch(map[string]*Manifest{"u1": v1, "u2": v2, "u3": v3, "u4": v4})

	plan, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3, v4}, 3, fetch)
	require.NoError(t, err)
	assert.Empty(t, plan.CompactIDs)
	assert.True(t, plan.KeepObjectKeys["d3"], "v3's direct file is in the views of v3 and v4")
	assert.Equal(t, []string{"d1"}, plan.PrunableObjectKeys(), "d3 is kept")
}
