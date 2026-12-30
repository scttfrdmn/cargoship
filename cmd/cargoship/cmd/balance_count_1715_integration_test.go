//go:build integration

package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_CountsOnlyTheVacatedChunksThatExisted pins #1715 item 2:
// balance --execute deletes each vacated chunk at every key it may be at (its
// key, its pre-#1012 twin, and the key it was read at, #1637). S3 answers a
// delete of a missing key with success, so "Deleted 2 of 2 vacated chunk(s)"
// counted, for the one chunk read at its prior key, its empty current key
// too. It counts the objects that existed, as delete (#1310) and prune
// (#1454) do.
//
// #3010 review, round 2: that chunk, read at its key before #1637, outside
// the upload's own roots, is kept, and named, so none of the one is deleted.
func TestBalance_CountsOnlyTheVacatedChunksThatExisted(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, prior1637, 2, 16*1024, 4, "STANDARD")
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Len(t, m.Chunks, 1, "2 files over 4 shards is one chunk, which the rebalance vacates")
	at := e.rebalanced1637(t, m)

	out, err := e.balance(t, prefix, id, nil, "--execute")
	require.NoError(t, err, out)
	assert.Contains(t, e.keys(t, prefix), at, "the vacated chunk is kept where it was read:\n%s", out)
	assert.Contains(t, out, "Deleted 0 of 1 vacated chunk(s)", "one chunk object existed, at its prior key")
	assert.Contains(t, out, "- s3://"+e.bucket+"/"+at+"\n", "named as kept")
}
