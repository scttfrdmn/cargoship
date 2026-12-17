package pipeline

import (
	"math"
	"math/bits"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRebalanceIDOffset pins the #1791 review's I1: each run's new chunk IDs
// start a random offset in [1, 2^40) above the manifest's ([1, 2^20) in a
// 32-bit build, #2500), so two runs of one upload don't write the same keys.
func TestRebalanceIDOffset(t *testing.T) {
	seen := map[int]bool{}
	for range 1000 {
		off, err := rebalanceIDOffset()
		require.NoError(t, err)
		require.GreaterOrEqual(t, off, 1)
		require.Less(t, off, rebalanceIDSpace)
		seen[off] = true
	}
	require.Greater(t, len(seen), 990, "the offsets must vary from run to run")
	if bits.UintSize == 64 {
		// #2516 review: a 64-bit build's space is the one #1791 chose, as each
		// release has written it (an int64, as 2^40 overflows a 32-bit int).
		require.Equal(t, int64(1)<<40, int64(rebalanceIDSpace))
	}
}

// TestFirstNewChunkID_RefusesIDsAnIntDoesntHold pins the #2516 review's
// should-fix. Each run numbers its chunks above the last run's, a random
// offset up, so the IDs only climb, and in a 32-bit build they reach the top
// of an int after about 2^11 to 2^12 runs (3 to 6 months of an hourly
// cron). Past it the IDs wrapped, negative and silent: the run wrote
// chunk-rebalance--N keys, which IsRebalanceChunkKey doesn't take for a
// balance's, and accrual refuses. A manifest with a chunk at the int's
// highest ID, which only a corrupt one has, wrapped on every architecture.
func TestFirstNewChunkID_RefusesIDsAnIntDoesntHold(t *testing.T) {
	chunks := func(ids ...int) []manifest.ChunkEntry {
		cs := make([]manifest.ChunkEntry, len(ids))
		for i, id := range ids {
			cs[i] = manifest.ChunkEntry{ID: id}
		}
		return cs
	}
	for _, tc := range []struct {
		name      string
		chunks    []manifest.ChunkEntry
		offset, n int
		want      int
		wantErr   string
	}{
		{name: "no chunks", offset: 7, n: 2, want: 7},
		{name: "above the highest", chunks: chunks(4, 0, 9, 2), offset: 5, n: 3, want: 15},
		// The bound keeps the ID after the run's last, the next it would
		// number, in an int too.
		{name: "the highest the run may start above", chunks: chunks(math.MaxInt - 6), offset: 2, n: 3,
			want: math.MaxInt - 3},
		{name: "the last ID past the top of an int", chunks: chunks(math.MaxInt - 4), offset: 2, n: 3,
			wantErr: "this run's 3 new chunk IDs would overflow"},
		{name: "the offset alone overflows", chunks: chunks(math.MaxInt - 2), offset: 5, n: 1,
			wantErr: "this run's 1 new chunk ID would overflow"},
		{name: "a chunk at the highest ID", chunks: chunks(1, math.MaxInt), offset: 1, n: 1,
			wantErr: "has the highest ID an int holds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := firstNewChunkID(tc.chunks, tc.offset, tc.n)
			if tc.wantErr != "" {
				require.Error(t, err, "got first ID %d", got)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Contains(t, err.Error(), "nothing was written")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
