package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRecordScan_AnAnchorAnotherCycleRaisedStands pins recordScan's first
// case (#1748 review): A loads a record anchored at 10, then B, a second
// agent sharing the cache, raises the anchor to 30. A's full version of 6, or
// its version recording 4 deletions, must leave B's 30: neither knows of the
// 20 files B found.
func TestRecordScan_AnAnchorAnotherCycleRaisedStands(t *testing.T) {
	for _, c := range []struct {
		name    string
		full    bool
		deleted int
	}{
		{"a full version of 6", true, 0},
		{"a version recording 4 deletions", false, 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			store, err := manifestcache.NewStore(t.TempDir())
			require.NoError(t, err)
			p := cacheTestParams(t, store)
			k := cacheKeyFor(p)
			then := time.Now().Add(-time.Hour)
			require.NoError(t, store.UpdateLastScan(k, func(manifestcache.LastScan, bool) (manifestcache.LastScan, bool) {
				return manifestcache.LastScan{Files: 10, At: then, Anchor: 10, AnchorAt: then}, true
			}))
			a := loadWriterScan(p)
			require.True(t, a.ok)
			require.Equal(t, 10, a.last.Anchor)
			require.Empty(t, loadWriterScan(p).raise(30, time.Now()), "B raises the anchor")

			res := &syncRunResult{DeltaSource: deltaSourceCache}
			res.recordScan(a, manifest.DeletionGuard{}, p.sourcePath, 6, c.full, c.deleted, time.Now())
			last, ok, err := store.LoadLastScan(k)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, 30, last.Anchor, "the anchor B raised stands")
		})
	}
}
