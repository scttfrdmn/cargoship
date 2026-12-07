package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPlanKeepLast_MixedChainMessage pins #1251. The refusal said a chain
// mixes "when the pipeline auto-selects the direct fast path for a small delta
// but packs a larger one", and that this was "tracked for a follow-up". The
// mode is chosen from the whole source tree, not the delta, and no issue
// tracked it. The message now gives the real causes, names the versions that
// differ, and links the tracking issue.
func TestPlanKeepLast_MixedChainMessage(t *testing.T) {
	v1, v2, v3, fetch := buildChain3()
	v2.Chunks = nil // v2 went direct
	_, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3}, 1, fetch)
	require.Error(t, err)
	msg := err.Error()
	assert.NotContains(t, msg, "small delta", "the mode is chosen from the whole tree, not the delta")
	assert.NotContains(t, msg, "tracked for a follow-up")
	for _, want := range []string{
		"whole source tree",
		"--direct-upload", "--force-direct-upload",
		"version 1 (upload u1) is chunked", "version 2 (upload u2) is direct",
		"fully restorable",
		"https://github.com/scttfrdmn/cargoship/issues/1269",
		// #1798 review round 1: a chunk-only flag mixes a small tree's dataset
		// too. Round 2: upload's incrementals keep the mode too, but for two
		// exceptions.
		"--shard-count", "a --compression-level other than 0", "keeps its dataset's mode",
		"an incremental of upload, sync or ghostship run", "a file over 5 GiB",
		// #1845 review: the tree chooses a full version's mode, and upload's
		// mode flags choose an incremental's outright.
		"between full versions", "--direct-upload=false or --direct-upload-threshold-mb 0 chooses its mode outright",
	} {
		assert.Contains(t, msg, want)
	}
	// Prune refuses a dataset with an encrypted-manifest version before it
	// judges the chain, so that is no cause of a chain it judges.
	assert.NotContains(t, msg, "--encrypt-manifest")
}
