//go:build integration

package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dustin/go-humanize"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeleteAndCost_ACompactedVersionsCompressedSizeCountsItsMergedChunks
// pins #2686, as #2679 pins list and info. A version dataset prune
// compacted lists the chunks of the versions it merged beside its own, but
// its shard statistics are its own version's (MergeChain doesn't recompute
// them). delete's plan and cost upload summed the shards' compressed sizes,
// so they left out the merged chunks, which are stored, billed, and deleted
// with the version. Both are reports: cost upload prices the objects it
// lists, and delete deletes and books those, so neither number feeds a
// budget.
func TestDeleteAndCost_ACompactedVersionsCompressedSizeCountsItsMergedChunks(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "compacted-size-2686"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	kept := ids[1]
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+kept)

	m := e.manifestOf(t, prefix, kept)
	require.Empty(t, m.PreviousManifestID, "a compacted version isn't chained")
	var want, own int64
	merged := 0
	for _, c := range m.Chunks {
		want += c.CompressedSize
		if strings.HasPrefix(c.S3Key, "uploads/"+kept+"/") {
			own += c.CompressedSize
		} else {
			merged++
		}
	}
	require.Positive(t, merged, "the compaction lists a chunk of the version it merged")
	require.NotEqual(t, humanize.Bytes(uint64(own)), humanize.Bytes(uint64(want)), "the test needs the two to print apart")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept

	t.Run("delete --dry-run", func(t *testing.T) {
		// #2653: a delete takes a merged version's objects once nothing has
		// been written in its root for orphanQuietPeriod, as long after a
		// prune; the listing dates them so.
		staleListing(t, nil)
		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
		require.NoError(t, err, out)
		assert.Contains(t, out, "   Compressed:       "+humanize.Bytes(uint64(want))+"\n", "delete's plan counts every chunk the version lists:\n%s", out)
	})

	t.Run("cost upload", func(t *testing.T) {
		out, err := runRootOut(t, "cost", "upload", url, "--region", testRegion, "--json")
		require.NoError(t, err, out)
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &got), out)
		const gib = 1 << 30
		assert.InDelta(t, float64(want)/gib, got["compressed_size_gb"], 1e-15, "cost upload counts every chunk the version lists")
	})
}
