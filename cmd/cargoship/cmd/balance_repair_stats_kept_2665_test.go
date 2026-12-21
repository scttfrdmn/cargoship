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
func TestPrintRepairFindings_SaysWhyTheShardStatisticsAreKept(t *testing.T) {
	r := &manifest.RebalanceRepairResult{
		RebalanceCheckResult: manifest.RebalanceCheckResult{UploadID: "u1", Unrecorded: 1},
		Repaired:             []manifest.RepairedFile{{Path: "a.txt", Key: "uploads/u1/shard-1/chunk-rebalance-7.tar", Original: "uploads/u0/shard-0/chunk-0.tar"}},
	}
	for _, kept := range []string{"", manifest.DescribeUnattributed(1, []string{"legacy/u0/shard-1/chunk-9.tar"})} {
		r.ShardStatsKept = kept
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
		}
	}
}
