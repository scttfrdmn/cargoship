package pipeline

import (
	"errors"
	"fmt"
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
		// The #2516 review, nit 1: the bound's other side. The run's last
		// ID would be the highest an int holds, which leaves no ID above it
		// for the next run, and a chunk there is refused as corrupt.
		{name: "the run's last ID the highest an int holds", chunks: chunks(math.MaxInt - 5), offset: 2, n: 3,
			wantErr: "this run's 3 new chunk IDs"},
		{name: "the last ID past the top of an int", chunks: chunks(math.MaxInt - 4), offset: 2, n: 3,
			wantErr: "this run's 3 new chunk IDs, numbered above the manifest's highest"},
		{name: "the offset alone overflows", chunks: chunks(math.MaxInt - 2), offset: 5, n: 1,
			wantErr: "this run's 1 new chunk ID, numbered above the manifest's highest"},
		{name: "a chunk at the highest ID", chunks: chunks(1, math.MaxInt), offset: 1, n: 1,
			wantErr: "has the highest ID an int holds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := firstNewChunkID(tc.chunks, tc.offset, tc.n)
			if tc.wantErr != "" {
				require.Error(t, err, "got first ID %d", got)
				assert.Contains(t, err.Error(), tc.wantErr)
				if tc.chunks[len(tc.chunks)-1].ID != math.MaxInt {
					// #2551 review: the offset said is the one this run drew,
					// and the verb agrees with the count.
					assert.Contains(t, err.Error(), fmt.Sprintf("the random offset this run drew, %d, above that", tc.offset))
					assert.NotContains(t, err.Error(), "up to")
					fit := "don't fit"
					if tc.n == 1 {
						fit = "doesn't fit"
					}
					assert.Contains(t, err.Error(), fit)
				}
				if bits.UintSize == 32 && tc.chunks[len(tc.chunks)-1].ID != math.MaxInt {
					// #2516 review, nit 2: plainly, what a 64-bit balance costs.
					assert.Contains(t, err.Error(), "after that balance no 32-bit build can read this upload")
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestRebalanceShards_RefusesChunkIDsBeforeItReadsAnything pins the #2516
// review's nit 2. firstNewChunkID refused only at step 3 of the run, after
// the source chunks were downloaded, which S3 bills (more for an archived
// class), and a dry run passed a balance the run then refused. The plan is
// checked now, against the highest offset a run may draw and a new chunk for
// each shard it moves files to, so a dry run refuses as the run does, and
// the run refuses before it reads anything: here with no S3 client at all.
func TestRebalanceShards_RefusesChunkIDsBeforeItReadsAnything(t *testing.T) {
	for _, tc := range []struct {
		name    string
		highest int // the manifest's highest chunk ID; one file moves, to one shard
		refused bool
	}{
		{name: "IDs that may overflow", highest: math.MaxInt - rebalanceIDSpace, refused: true},
		{name: "the highest the plan passes", highest: math.MaxInt - rebalanceIDSpace - 1},
	} {
		for _, dry := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, dry run %v", tc.name, dry), func(t *testing.T) {
				m := imbalancedManifest()
				m.Chunks[0].ID = tc.highest
				res, err := RebalanceShards(t.Context(), m, &RebalanceConfig{ImbalanceThreshold: 2.0, DryRun: dry})
				var refused *RefusalError
				switch {
				case tc.refused:
					require.ErrorAs(t, err, &refused, "the plan's IDs are refused, dry run or not: %+v", res)
					assert.Contains(t, err.Error(), "new chunk ID")
					assert.Contains(t, err.Error(), fmt.Sprintf("a random offset of up to %d above that", rebalanceIDSpace-1),
						"the plan is checked against the highest offset a run may draw")
					assert.Contains(t, err.Error(), "nothing was read or written")
				case dry:
					require.NoError(t, err)
					require.NotNil(t, res.Plan)
					assert.Len(t, res.Plan.Moves, 1)
				default:
					// Past the check, the run needs S3 to read the chunks.
					require.Error(t, err)
					assert.False(t, errors.As(err, &refused), "%v", err)
					assert.Contains(t, err.Error(), "S3 client required")
				}
			})
		}
	}
}
