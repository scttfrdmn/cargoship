//go:build integration

package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_ReportsAKeptPriorKeySource pins #1691 item 1: balance --execute
// reads a source chunk at its prior key (#1637) that it then doesn't delete,
// because another upload is stored in that key's root (the same upload copied
// to the bucket root). It said nothing, so the chunk was left unreferenced by
// the rebalanced upload, and still billed, without a word. It is now listed as
// Kept, as delete and prune list theirs.
func TestBalance_ReportsAKeptPriorKeySource(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, prior1637, 2, 16*1024, 4, "STANDARD")
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Len(t, m.Chunks, 1, "2 files over 4 shards is one chunk, which the rebalance vacates")
	e.rebalancedAtKey(t, m)
	prior := "uploads/" + id + "/" + m.Chunks[0].S3Key[len("uploads/"+id+"/"):]
	e.copyToRoot(t, id)
	e.deleteKeys(t, chunkKeysOf(e.keys(t, prefix+"/uploads/"+id))...)
	require.Contains(t, e.keys(t, "uploads/"+id), prior, "the copy's chunk is at the original's prior key")

	out, err := e.balance(t, prefix, id, nil, "--execute")
	require.NoError(t, err, out)
	assert.Contains(t, e.keys(t, "uploads/"+id), prior, "the copy's chunk stays")
	assert.Contains(t, out, "Kept:", "balance must say it left the chunk it read in place:\n%s", out)
	assert.Contains(t, out, prior)
}
