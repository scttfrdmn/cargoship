//go:build integration

package cmd

import (
	"bytes"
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

// TestPrune_RefusesADatasetCopiedFromAnotherBucket pins #2090. prune refused
// a dataset whose manifests record another prefix (#1023), but not one whose
// manifests record another bucket, as a dataset copied or replicated from
// another bucket has. It compacted and deleted in the bucket it was given,
// and the undo of a compaction went to the bucket the manifest records, as a
// plain write over the original's manifest. Now it refuses, and nothing in
// either bucket changes.
func TestPrune_RefusesADatasetCopiedFromAnotherBucket(t *testing.T) {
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
	original, copied := objectsUnder2090(t, e.s3, e.bucket, prefix), objectsUnder2090(t, e.s3, copyBucket, prefix)

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+copyBucket+"/"+prefix,
		"--dataset-id", id, "--keep-last", "1", "--force", "--region", testRegion)

	assert.Equal(t, copied, objectsUnder2090(t, e.s3, copyBucket, prefix), "prune changed the copy")
	assert.Equal(t, original, objectsUnder2090(t, e.s3, e.bucket, prefix), "prune changed the bucket the copy records")
	require.Error(t, err, "prune of a dataset whose manifests record another bucket must be refused: %s", out)
	assert.Contains(t, err.Error(), "prune does not yet support a copied or moved dataset")
	assert.Contains(t, err.Error(), `records bucket "`+e.bucket+`" but was read from "`+copyBucket+`"`)
}

// TestPrune_TakesAManifestThatRecordsNoBucketAsThisBucketsOwn guards the
// other half of #2090's refusal: a dataset whose manifests record no bucket
// is this bucket's, as balance takes one (#1209), and is pruned here. It
// passes before the fix too.
func TestPrune_TakesAManifestThatRecordsNoBucketAsThisBucketsOwn(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "prune-2090-none"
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
	for _, v := range vs {
		v.Bucket = ""
		body, err := v.ToJSONCompressed()
		require.NoError(t, err)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(manifest.UploadKey(prefix, v.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body),
			ContentEncoding: aws.String("gzip")})
		require.NoError(t, err)
	}

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix,
		"--dataset-id", id, "--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	kept := deletionTestVersions(t, e, prefix)
	require.Len(t, kept, 1, out)
	assert.Empty(t, kept[0].PreviousManifestID, "the kept version is compacted")
	assert.Equal(t, e.bucket, kept[0].Bucket, "and its compaction records this bucket")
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
