package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestPrintShardBalance_AVerdictLeavingEntriesOutIsUnknown pins the review
// of #2665, round 6 (a nit): the analysis counts only the entries whose
// upload it can tell, so with any it can't, its counts can't say whether
// the shards are balanced. It said BALANCED or IMBALANCED from them.
func TestPrintShardBalance_AVerdictLeavingEntriesOutIsUnknown(t *testing.T) {
	for _, balanced := range []bool{true, false} {
		b := &ShardBalance{IsBalanced: balanced, ImbalanceRatio: 1, UnattributedEntries: 2,
			UnattributedKeys: []string{"legacy/u/shard-0/chunk-0.tar.zst"}}
		out := captureStdout2004(t, func() { PrintShardBalance(b) })
		assert.Contains(t, out, "Status:         ❔ UNKNOWN: the counts leave out 2 entries whose upload can't be told")
		assert.NotContains(t, out, "BALANCED")
	}
}
