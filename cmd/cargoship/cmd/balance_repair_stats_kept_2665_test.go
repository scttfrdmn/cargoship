package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrintRepairFindings_SaysWhyTheShardStatisticsAreKept pins the review
// of #2665, round 3, finding 1: a repair that repairs a file of a compacted
// version with an entry whose upload its key can't tell keeps the shard
// statistics the manifest records rather than recount them
// (RebalanceRepairResult.ShardStatsKept), and says so, with the keys.
// Round 4, finding 1: it moves each repaired file in them, and says that
// too (ShardStatsMoved), one line a file.
func TestPrintRepairFindings_SaysWhyTheShardStatisticsAreKept(t *testing.T) {
	r := &manifest.RebalanceRepairResult{
		RebalanceCheckResult: manifest.RebalanceCheckResult{UploadID: "u1", Unrecorded: 1},
		Repaired:             []manifest.RepairedFile{{Path: "a.txt", Key: "uploads/u1/shard-1/chunk-rebalance-7.tar", Original: "uploads/u0/shard-0/chunk-0.tar"}},
	}
	moved := []manifest.ShardStatsMove{
		{Path: "a.txt", Size: 38, From: 1, To: 0},
		{Path: "b.bin", PartIndex: 2, Size: 9, From: 1, To: -1},
		{Path: "c.txt", Size: 5, From: -1, To: 3},
	}
	wantMoved := []string{
		"   ⚠ In them a.txt (38 bytes) is now counted in shard 0, no longer in shard 1\n",
		"   ⚠ In them b.bin part 2 (9 bytes) is no longer counted in shard 1: its original chunk is in no shard of " +
			"this upload\n",
		"   ⚠ In them c.txt (5 bytes) is now counted in shard 3\n",
	}
	for _, kept := range []string{"", manifest.DescribeUnattributed(1, []string{"legacy/u0/shard-1/chunk-9.tar"})} {
		r.ShardStatsKept, r.ShardStatsMoved = kept, nil
		if kept != "" {
			r.ShardStatsMoved = moved
		}
		for _, state := range []repairState{repairDry, repairStored} {
			var out bytes.Buffer
			printRepairFindings(&out, r, state)
			if kept == "" {
				assert.NotContains(t, out.String(), "shard statistics", "state %v", state)
				continue
			}
			assert.Contains(t, out.String(), "shard statistics are kept as the manifest records them, not recounted: "+
				"1 entry of the manifest names an object whose key names no upload under its prefix (uploads/<id>/): "+
				"legacy/u0/shard-1/chunk-9.tar", "state %v", state)
			for _, line := range wantMoved {
				assert.Contains(t, out.String(), line, "state %v", state)
			}
		}
	}
}
