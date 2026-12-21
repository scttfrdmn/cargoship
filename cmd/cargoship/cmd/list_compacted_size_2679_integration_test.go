//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/dustin/go-humanize"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListAndInfo_ACompactedVersionsCompressedSizeCountsItsMergedChunks pins
// #2679. A version dataset prune compacted lists the chunks of the versions
// it merged beside its own, and its uncompressed total counts their files,
// but its shard statistics are its own version's: MergeChain doesn't
// recompute them. list and info summed the shards' compressed sizes for a
// manifest that isn't chained, so they left out the merged chunks, which
// are stored and billed.
func TestListAndInfo_ACompactedVersionsCompressedSizeCountsItsMergedChunks(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "list-compacted-2679"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	kept := ids[1]
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+kept)

	m := e.manifestOf(t, prefix, kept)
	require.Empty(t, m.PreviousManifestID, "a compacted version isn't chained")
	var want int64
	merged := 0
	for _, c := range m.Chunks {
		want += c.CompressedSize
		if !strings.HasPrefix(c.S3Key, "uploads/"+kept+"/") {
			merged++
		}
	}
	require.Positive(t, merged, "the compaction lists a chunk of the version it merged")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept

	assert.Equal(t, want, runListJSON(t, url).CompressedBytes, "list --json counts every chunk the version lists")
	out, err = runOut(t, NewListCmd(), url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, " uncompressed, "+humanize.Bytes(uint64(want))+" compressed", "list")
	out, err = runOut(t, NewInfoCmd(), url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Compressed Size:  "+humanize.Bytes(uint64(want))+" (", "info")
}
