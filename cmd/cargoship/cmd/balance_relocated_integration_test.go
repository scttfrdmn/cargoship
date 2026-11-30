//go:build integration

package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalanceExecute_RefusesARelocatedCopy pins #1023 for balance. Rebalancing
// works at the prefix the manifest records, so `balance --execute` of a copy
// at final/ rewrote the ORIGINAL's manifest at staging/ (and would move and
// delete the original's chunks).
func TestBalanceExecute_RefusesARelocatedCopy(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const id = "20260101-reloc"
	newManifest := func(source string) *manifest.Manifest {
		return &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: e.bucket, Prefix: "staging",
			SourcePath: source, ShardCount: 1, TotalFiles: 1,
			Shards: []manifest.ShardEntry{{ID: 0, FileCount: 1, ChunkCount: 1}},
			Chunks: []manifest.ChunkEntry{{ID: 0, ShardID: 0, S3Key: "uploads/" + id + "/shard-0/chunk-0.tar.zst"}},
			Files:  []manifest.FileEntry{{Path: "/src/a", Size: 1, S3Key: "uploads/" + id + "/shard-0/chunk-0.tar.zst"}}}
	}
	// The copy at final/ (it records staging/, like any copy), then the original.
	require.NoError(t, newManifest("/the-copy").UploadToS3(ctx, e.s3, true))
	_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
		CopySource: aws.String(e.bucket + "/staging/uploads/" + id + "/manifest.json.gz"),
		Key:        aws.String("final/uploads/" + id + "/manifest.json.gz")})
	require.NoError(t, err)
	require.NoError(t, newManifest("/the-original").UploadToS3(ctx, e.s3, true))

	c := NewBalanceCmd()
	c.SetArgs([]string{"s3://" + e.bucket + "/final/uploads/" + id, "--execute", "--region", testRegion})
	c.SilenceUsage, c.SilenceErrors = true, true
	err = c.Execute()

	orig, derr := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "staging", id)
	require.NoError(t, derr)
	assert.Equal(t, "/the-original", orig.SourcePath, "balance --execute of the copy rewrote the original's manifest")
	require.Error(t, err, "balance --execute of a relocated copy must be refused")
	assert.Contains(t, err.Error(), "copied or moved")
}
