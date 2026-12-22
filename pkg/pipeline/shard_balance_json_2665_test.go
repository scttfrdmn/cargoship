package pipeline

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestAnalyzeShardBalance_AVerdictLeavingEntriesOutIsntBalanced pins the
// review of #2665, round 8, finding 2. With entries whose upload can't be
// told, the analysis returned early, and IsBalanced came from counts that
// leave them out: a compacted version whose own files are spread evenly
// was reported "IsBalanced": true by --format json, while the table said
// UNKNOWN and --execute refused it. IsBalanced is false then: the counts
// can't say the shards are balanced.
func TestAnalyzeShardBalance_AVerdictLeavingEntriesOutIsntBalanced(t *testing.T) {
	v1 := syncedVersion("v1", "", 2, placed{"/s/a.dat", 0, 100})
	v2 := syncedVersion("v2", "v1", 2, placed{"/s/g.dat", 0, 300}, placed{"/s/h.dat", 1, 300})
	m := manifest.MergeChain([]*manifest.Manifest{v2, v1})
	legacyKeys(m, "v1")

	b, err := AnalyzeShardBalance(m, 1.5)
	require.NoError(t, err)
	require.Equal(t, 2, b.UnattributedEntries, "a.dat's entry and its chunk's")
	assert.InDelta(t, 1.0, b.ImbalanceRatio, 1e-9, "v2's own files are spread evenly")
	assert.False(t, b.IsBalanced, "counts that leave entries out can't say the shards are balanced")

	// As `balance --format json` prints it (outputBalanceJSON).
	raw, err := json.Marshal(b)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, false, got["IsBalanced"], "%s", raw)
	assert.Equal(t, float64(2), got["UnattributedEntries"], "%s", raw)

	// Without such entries, the verdict is the counts'.
	own := syncedVersion("v3", "", 2, placed{"/s/g.dat", 0, 300}, placed{"/s/h.dat", 1, 300})
	b, err = AnalyzeShardBalance(own, 1.5)
	require.NoError(t, err)
	assert.True(t, b.IsBalanced)
}
