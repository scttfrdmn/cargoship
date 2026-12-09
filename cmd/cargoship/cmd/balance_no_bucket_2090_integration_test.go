//go:build integration

package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalanceExecute_StoresAManifestThatRecordsNoBucketHere pins #2090 for
// balance. A manifest that records no bucket is the bucket's it was read
// from (refuseRelocatedRebalance, #1209), but the rebalanced manifest was
// stored in the bucket it records: none. Now it is stored where it was read.
func TestBalanceExecute_StoresAManifestThatRecordsNoBucketHere(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "balance-2090"
	src := t.TempDir()
	for i := range 8 {
		buf := make([]byte, 2048)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.dat", i)), buf, 0o600))
	}
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--shard-count", "4")
	require.NoError(t, err, out)
	id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	key := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	m, err := manifest.FromJSONCompressed(e.object(t, key))
	require.NoError(t, err)
	m.Bucket = ""
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: bytes.NewReader(body), ContentEncoding: aws.String("gzip")})
	require.NoError(t, err)

	out, err = e.balance(t, prefix, id, nil, "--execute", "--yes", "--threshold", "1.01")
	require.NoError(t, err, out)
	require.NotEmpty(t, rebalanceChunks(e.keys(t, prefix)), "the balance wrote chunks:\n%s", out)
	got := e.manifestOf(t, prefix, id)
	assert.Equal(t, e.bucket, got.Bucket, "the rebalanced manifest is stored here, and records it")
	assert.True(t, slices.ContainsFunc(got.Chunks, func(c manifest.ChunkEntry) bool {
		return strings.Contains(c.S3Key, "/chunk-rebalance-")
	}), "the manifest stored is the rebalanced one")
}
