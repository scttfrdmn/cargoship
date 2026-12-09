//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_PrunesADatasetCopiedFromAnotherBucketThere guards #2090's
// re-target. A dataset copied or replicated from another bucket keeps
// manifests that record that bucket. prune reads, compacts and deletes only in
// the bucket it is given, and records it in the compaction, so it prunes the
// copy there and leaves the original as it was. Only the undo of a
// compaction wrote to the bucket a manifest records
// (TestUndoIfAncestorChanged_StoresTheUndoInThePrunedBucket). It passes
// before the fix too: it keeps the copy's prune from being refused, as a
// prune of a cross-version fixture loaded into another bucket is
// (TestPrune_CompactsAnOldRootChainRestorably).
func TestPrune_PrunesADatasetCopiedFromAnotherBucketThere(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "prune-2090"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	p := filepath.Join(src, "a.txt")
	require.NoError(t, os.WriteFile(p, []byte("cargoship-test a, edited\n"), 0o600))
	mt := time.Now().Add(5 * time.Minute)
	require.NoError(t, os.Chtimes(p, mt, mt))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	id, err := manifest.DatasetIDOf(ctx, vs[0], nil)
	require.NoError(t, err)

	// The copy: every object of the dataset, at the same keys in another
	// bucket. Its manifests record e.bucket, like any copy's.
	copyBucket := e.bucket + "-copy"
	_, err = e.s3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(copyBucket)})
	require.NoError(t, err)
	dropBucketAtCleanup(t, e.s3, copyBucket)
	for _, key := range e.keys(t, prefix) {
		_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(copyBucket),
			CopySource: aws.String(e.bucket + "/" + key), Key: aws.String(key)})
		require.NoError(t, err)
	}
	original := objectsUnder2090(t, e.s3, e.bucket, prefix)

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+copyBucket+"/"+prefix,
		"--dataset-id", id, "--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, out)

	assert.Equal(t, original, objectsUnder2090(t, e.s3, e.bucket, prefix), "prune changed the bucket the copy records")
	kept, err := manifest.DownloadFromS3(ctx, e.s3, copyBucket, prefix, vs[1].UploadID)
	require.NoError(t, err)
	assert.Empty(t, kept.PreviousManifestID, "the copy's kept version is compacted")
	assert.Equal(t, copyBucket, kept.Bucket, "and its compaction records the copy's bucket")
	_, err = manifest.DownloadFromS3(ctx, e.s3, copyBucket, prefix, vs[0].UploadID)
	assert.True(t, manifest.IsNotFound(err), "the copy's older version is pruned: %v", err)
}

// objectsUnder2090 is each object under prefix in bucket, by key, with its
// ETag.
func objectsUnder2090(t *testing.T, client *s3.Client, bucket, prefix string) map[string]string {
	t.Helper()
	objects := make(map[string]string)
	pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix + "/")})
	for pages.HasMorePages() {
		page, err := pages.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			objects[aws.ToString(o.Key)] = aws.ToString(o.ETag)
		}
	}
	return objects
}
