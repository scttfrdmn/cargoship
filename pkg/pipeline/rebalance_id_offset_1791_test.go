package pipeline

import (
	"testing"

	"github.com/stretchr/testify/require"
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
}
