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
	relocatedCopy(t, e, id)

	c := NewBalanceCmd()
	c.SetArgs([]string{"s3://" + e.bucket + "/final/uploads/" + id, "--execute", "--region", testRegion})
	c.SilenceUsage, c.SilenceErrors = true, true
	err := c.Execute()

	orig, derr := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "staging", id)
	require.NoError(t, derr)
	assert.Equal(t, "/the-original", orig.SourcePath, "balance --execute of the copy rewrote the original's manifest")
	require.Error(t, err, "balance --execute of a relocated copy must be refused")
	assert.Contains(t, err.Error(), "copied or moved")
}

// relocatedCopy stores upload id's manifest at staging/, the original, and
// a copy of it at final/, which records staging/, as any copy does.
func relocatedCopy(t *testing.T, e *uploadEmulator, id string) {
	t.Helper()
	ctx := context.Background()
	newManifest := func(source string) *manifest.Manifest {
		return &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: e.bucket, Prefix: "staging",
			SourcePath: source, ShardCount: 1, TotalFiles: 1,
			Shards: []manifest.ShardEntry{{ID: 0, FileCount: 1, ChunkCount: 1}},
			Chunks: []manifest.ChunkEntry{{ID: 0, ShardID: 0, S3Key: "uploads/" + id + "/shard-0/chunk-0.tar.zst"}},
			Files:  []manifest.FileEntry{{Path: "/src/a", Size: 1, S3Key: "uploads/" + id + "/shard-0/chunk-0.tar.zst"}}}
	}
	// The copy at final/, then the original.
	require.NoError(t, newManifest("/the-copy").UploadToS3(ctx, e.s3, true))
	_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
		CopySource: aws.String(e.bucket + "/staging/uploads/" + id + "/manifest.json.gz"),
		Key:        aws.String("final/uploads/" + id + "/manifest.json.gz")})
	require.NoError(t, err)
	require.NoError(t, newManifest("/the-original").UploadToS3(ctx, e.s3, true))
}

// TestBalanceDryRun_SaysACopyWouldBeRefused (the review of #2466): a dry
// run of a copy showed its plan and exited 0, where --execute refuses the
// copy. As for a version --execute refuses (#2450), the dry run says the
// run would be refused, and exits 1.
func TestBalanceDryRun_SaysACopyWouldBeRefused(t *testing.T) {
	e := newUploadEmulator(t)
	const id = "20260101-reloc-dry"
	relocatedCopy(t, e, id)
	objects := func() []map[string]string {
		return []map[string]string{objectsUnder2090(t, e.s3, e.bucket, "final"), objectsUnder2090(t, e.s3, e.bucket, "staging")}
	}
	before := objects()
	require.NotEmpty(t, before[0])
	require.NotEmpty(t, before[1])

	out, err := runOut(t, NewBalanceCmd(), "s3://"+e.bucket+"/final/uploads/"+id, "--dry-run", "--region", testRegion)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "⛔ This balance --execute would be REFUSED: refusing to rebalance "+id+": ")
	assert.Contains(t, out, "(a copied or moved upload)")
	assert.Equal(t, before, objects(), "a dry run writes and deletes nothing")
}

// TestBalanceExecute_RefusesACopyInAnotherBucket pins #1209. A copy at the same
// prefix in another bucket passed the #1023 prefix check, so `balance
// --execute` moved and deleted chunks in the bucket it read the manifest from
// (the copy's) but stored the updated manifest in the bucket the manifest
// records (the original's), overwriting the original's manifest.
func TestBalanceExecute_RefusesACopyInAnotherBucket(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	copyBucket := e.bucket + "-copy"
	_, err := e.s3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(copyBucket)})
	require.NoError(t, err)
	dropBucketAtCleanup(t, e.s3, copyBucket)
	const id = "20260101-xbucket"
	newManifest := func(source string) *manifest.Manifest {
		return &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: e.bucket, Prefix: "data",
			SourcePath: source, ShardCount: 1, TotalFiles: 1,
			Shards: []manifest.ShardEntry{{ID: 0, FileCount: 1, ChunkCount: 1}},
			Chunks: []manifest.ChunkEntry{{ID: 0, ShardID: 0, S3Key: "uploads/" + id + "/shard-0/chunk-0.tar.zst"}},
			Files:  []manifest.FileEntry{{Path: "/src/a", Size: 1, S3Key: "uploads/" + id + "/shard-0/chunk-0.tar.zst"}}}
	}
	// The copy in copyBucket (it records e.bucket, like any copy), then the original.
	require.NoError(t, newManifest("/the-copy").UploadToS3(ctx, e.s3, true))
	_, err = e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(copyBucket),
		CopySource: aws.String(e.bucket + "/data/uploads/" + id + "/manifest.json.gz"),
		Key:        aws.String("data/uploads/" + id + "/manifest.json.gz")})
	require.NoError(t, err)
	require.NoError(t, newManifest("/the-original").UploadToS3(ctx, e.s3, true))

	c := NewBalanceCmd()
	c.SetArgs([]string{"s3://" + copyBucket + "/data/uploads/" + id, "--execute", "--region", testRegion})
	c.SilenceUsage, c.SilenceErrors = true, true
	err = c.Execute()

	orig, derr := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "data", id)
	require.NoError(t, derr)
	assert.Equal(t, "/the-original", orig.SourcePath, "balance --execute of the copy rewrote the original's manifest in the other bucket")
	require.Error(t, err, "balance --execute of a copy in another bucket must be refused")
	assert.Contains(t, err.Error(), "copied or moved")
}
