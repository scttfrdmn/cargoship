package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSelectAsOf_AfterACompaction pins #2706: a compaction kept its
// version's own CreatedAt, and has no ancestors, so selectAsOf counted it
// from that alone. After a writer's clock stepped back, v3, built on v2 of
// 20h, was recorded at 15h; before a prune, --as-of 17h took v1, and after a
// prune compacted v3's chain into v3, it took v3, which holds v2's change of
// 20h. The compaction records the newest CreatedAt of the versions it merged
// (manifest.CompactionRecord.NewestCreatedAt), and is counted from it.
func TestSelectAsOf_AfterACompaction(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	v := func(id, prev string, ord, h int) *manifest.Manifest {
		sync := manifest.SyncTypeIncremental
		if prev == "" {
			sync = manifest.SyncTypeFull
		}
		return &manifest.Manifest{UploadID: id, DatasetID: "ds", VersionOrdinal: ord, PreviousManifestID: prev,
			SyncType: sync, CreatedAt: at(h), Bucket: "b", Prefix: "p"}
	}
	pick := func(t *testing.T, all []*manifest.Manifest, h int) string {
		t.Helper()
		m, err := selectDatasetVersion(ctx, all, nil, "ds", 0, at(h))
		if err != nil {
			return err.Error()
		}
		return m.UploadID
	}
	// compact is the compaction of chain, newest first, as prune stores it
	// and a later command reads it back.
	compact := func(t *testing.T, chain ...*manifest.Manifest) *manifest.Manifest {
		t.Helper()
		merged := manifest.MergeView(chain)
		asCompaction(merged, chain, time.Time{}, "b", "p", chain[0].UploadID, "ds")
		data, err := merged.ToJSON()
		require.NoError(t, err)
		c, err := manifest.FromJSON(data)
		require.NoError(t, err)
		return c
	}
	v1, v2 := v("v1", "", 1, 10), v("v2", "v1", 2, 20)
	v3 := v("v3", "v2", 3, 15) // the clock stepped back

	require.Equal(t, "v1", pick(t, []*manifest.Manifest{v1, v2, v3}, 17), "before a prune")

	c3 := compact(t, v3, v2, v1)
	require.NotNil(t, c3.Compaction)
	assert.Equal(t, at(20), c3.Compaction.NewestCreatedAt, "v2's, the newest it merged")
	assert.Equal(t, at(15), c3.CreatedAt, "its own CreatedAt is kept")
	assert.Equal(t, at(20), c3.NewestCreatedAt())

	assert.Equal(t, "v1", pick(t, []*manifest.Manifest{v1, c3}, 17), "v1 kept beside the compaction")
	assert.Contains(t, pick(t, []*manifest.Manifest{c3}, 17), "has no version at or before",
		"the compaction alone holds a change of 20h")
	assert.Equal(t, "v3", pick(t, []*manifest.Manifest{v1, c3}, 21))

	// A version built on the compaction counts from it, and so does a
	// compaction of that version over it.
	v4 := v("v4", "v3", 4, 16)
	assert.Equal(t, "v1", pick(t, []*manifest.Manifest{v1, c3, v4}, 17))
	assert.Equal(t, "v4", pick(t, []*manifest.Manifest{v1, c3, v4}, 21))
	c4 := compact(t, v4, c3)
	assert.Equal(t, at(20), c4.Compaction.NewestCreatedAt, "the newest the compaction it merged recorded")
	assert.Equal(t, "v1", pick(t, []*manifest.Manifest{v1, c4}, 17))

	// A compaction an earlier release stored records none, and counts from
	// its own CreatedAt, as before.
	old := compact(t, v3, v2, v1)
	old.Compaction.NewestCreatedAt = time.Time{}
	assert.Equal(t, at(15), old.NewestCreatedAt())
	assert.Equal(t, "v3", pick(t, []*manifest.Manifest{v1, old}, 17))
}
