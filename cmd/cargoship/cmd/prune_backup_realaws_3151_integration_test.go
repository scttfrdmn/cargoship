//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// realS3Target returns the bucket and region of the real-AWS lane
// (.github/workflows/real-aws-integration.yml), and skips t unless the run
// opted into real AWS as that lane does, with the flag this package's other
// real-AWS tests gate on: CARGOSHIP_ENABLE_AWS_INTEGRATION_TESTS=true, plus
// CARGOSHIP_TEST_BUCKET and no AWS_ENDPOINT_URL. The emulator tests of this
// package set AWS_ENDPOINT_URL for themselves, each one; this one runs against
// whatever the default credential chain reaches.
func realS3Target(t *testing.T) (bucket, region string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if os.Getenv("CARGOSHIP_ENABLE_AWS_INTEGRATION_TESTS") != "true" {
		t.Skip("real S3 required (#3151); set CARGOSHIP_ENABLE_AWS_INTEGRATION_TESTS=true, CARGOSHIP_TEST_BUCKET, " +
			"AWS_REGION and AWS credentials")
	}
	bucket = os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		t.Skip("real S3: CARGOSHIP_TEST_BUCKET is not set")
	}
	if os.Getenv("AWS_ENDPOINT_URL") != "" {
		t.Skip("real S3: AWS_ENDPOINT_URL is set, so this run isn't against real S3")
	}
	region = os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	return bucket, region
}

// deleteUnderPrefix deletes every object under prefix+"/" in bucket, as a
// real-AWS test's cleanup: the lane's bucket is shared.
func deleteUnderPrefix(t *testing.T, client *s3.Client, bucket, prefix string) {
	t.Helper()
	ctx := context.Background()
	pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
		Prefix: aws.String(prefix + "/")})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			t.Logf("clean up s3://%s/%s: list: %v", bucket, prefix, err)
			return
		}
		for _, o := range page.Contents {
			if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: o.Key}); err != nil {
				t.Logf("clean up s3://%s/%s: %v", bucket, aws.ToString(o.Key), err)
			}
		}
	}
}

// TestRealAWS_PruneCompactionBacksUpWithAConditionalCopy pins #3151 on real
// S3. Since #3138, dataset prune's compaction backup, a CopyObject with
// If-None-Match: *, fails closed when the store answers 501, where it was sent
// again without the condition. AWS added the condition on CopyObject in 2025,
// and one AWS page still says such a copy is answered 501. So a prune that
// compacts must succeed on real S3, its backup stored and marked checked; and
// the copy the backup is must be stored at a free key and refused (412) at a
// taken one: S3 neither answers it 501 nor ignores the condition.
func TestRealAWS_PruneCompactionBacksUpWithAConditionalCopy(t *testing.T) {
	bucket, region := realS3Target(t)
	isolateDataHome(t)
	// The commands cache their S3 client per bucket; an emulator test's
	// cached client would send this one to the emulator.
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	cfg, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(region))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg)
	prefix := fmt.Sprintf("cargoship-realaws-3151/%d", time.Now().UnixNano())
	t.Cleanup(func() { deleteUnderPrefix(t, client, bucket, prefix) })
	pruneBacksUpWithAConditionalCopy(t, &uploadEmulator{s3: client, bucket: bucket}, region, prefix)
}

// TestPrune_CompactionBacksUpWithAConditionalCopy is the real-AWS test's
// twin at the emulator, so that every lane runs its steps.
func TestPrune_CompactionBacksUpWithAConditionalCopy(t *testing.T) {
	e := newUploadEmulator(t)
	pruneBacksUpWithAConditionalCopy(t, e, testRegion, "conditional-backup-copy")
}

// pruneBacksUpWithAConditionalCopy syncs two versions under prefix at e, in
// region, prunes the first, which compacts the second, and checks that the
// prune backed the second's manifest up and restores it whole. Then it makes
// the backup's copy itself, If-None-Match: *, to a key of its own twice: the
// first is stored, and the second refused with 412.
func pruneBacksUpWithAConditionalCopy(t *testing.T, e *uploadEmulator, region, prefix string) {
	t.Helper()
	ctx := context.Background()
	dest := "s3://" + e.bucket + "/" + prefix
	want, kept, dataset := twoVersionsUnder(t, e, region, prefix)

	out, err := runOut(t, NewDatasetCmd(), "prune", dest, "--dataset-id", dataset, "--keep-last", "1", "--force",
		"--region", region)
	require.NoError(t, err, "a prune that compacts, so backs up with If-None-Match: *, succeeds:\n%s", out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	current := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	compacted, src, err := manifest.DownloadFromS3WithOptions(ctx, e.s3, nil, e.bucket, prefix, kept,
		manifest.DownloadOptions{ETag: true})
	require.NoError(t, err)
	assert.Empty(t, compacted.PreviousManifestID, "the kept version is compacted")
	head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(current + preCompactBackupSuffix)})
	require.NoError(t, err, "the backup is stored")
	assert.Equal(t, compactionChecked, head.Metadata[compactionMetaKey], "and its compaction checked")
	restoresIn(t, dest+"/uploads/"+kept, region, want)

	sse, err := manifestStoredAs(ctx, e.s3, e.bucket, kept, current, src)
	require.NoError(t, err)
	probe := current + ".cargoship-3151-probe"
	etag, err := storeCompactionBackup(ctx, io.Discard, e.s3, e.bucket, kept, current, probe, "run-3151-a", src, sse)
	require.NoError(t, err, "a CopyObject with If-None-Match: * to a free key is stored")
	assert.NotEmpty(t, etag)
	// Another prune's run: one that recorded this run would take the backup
	// for an earlier attempt of its own copy.
	_, err = storeCompactionBackup(ctx, io.Discard, e.s3, e.bucket, kept, current, probe, "run-3151-b", src, sse)
	require.Error(t, err, "If-None-Match on CopyObject isn't ignored: the key is taken")
	var apiErr smithy.APIError
	require.True(t, errors.As(err, &apiErr), "%v", err)
	assert.Equal(t, "PreconditionFailed", apiErr.ErrorCode(), "%v", err)
	assert.Contains(t, err.Error(), "another prune is compacting upload "+kept)
	t.Logf("%s: dataset prune compacted %s with a conditional backup copy; a second copy to the taken key got %s",
		region, kept, apiErr.ErrorCode())
}

// twoVersionsUnder syncs two versions of 2 files of 16 KiB under prefix at
// e, in region, as compactionRaceChain does: the second changes f000, so f001
// stays in the first's chunk, which the second names, and a prune of the
// first compacts the second. It returns the files as the second holds them,
// its upload ID, and the dataset's ID.
func twoVersionsUnder(t *testing.T, e *uploadEmulator, region, prefix string) (want map[string]string, kept, dataset string) {
	t.Helper()
	body := func(tag string) string {
		b := make([]byte, 16*1024)
		_, err := rand.Read(b)
		require.NoError(t, err)
		return tag + string(b)
	}
	want = map[string]string{"f000.dat": body("v1"), "f001.dat": body("v1")}
	src := writeSourceTree(t, want)
	syncOnce := func() {
		t.Helper()
		out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", region, "--quiet",
			"--shard-count", "4")
		require.NoError(t, err, out)
	}
	syncOnce()
	want["f000.dat"] = body("v2")
	p := filepath.Join(src, "f000.dat")
	require.NoError(t, os.WriteFile(p, []byte(want["f000.dat"]), 0o600))
	later := time.Now().Add(5 * time.Minute)
	require.NoError(t, os.Chtimes(p, later, later))
	syncOnce()

	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	require.Equal(t, vs[0].UploadID, vs[1].PreviousManifestID, "the second version builds on the first")
	dataset, err := manifest.DatasetIDOf(context.Background(), vs[0], nil)
	require.NoError(t, err)
	return want, vs[1].UploadID, dataset
}

// restoresIn is restoresAll in region.
func restoresIn(t *testing.T, url, region string, want map[string]string) {
	t.Helper()
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--region", region, "--all")
	require.NoError(t, err, out)
	for rel, body := range want {
		got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
		require.NoError(t, err, "restore output:\n%s", out)
		assert.True(t, string(got) == body, "%s must restore byte-identical", rel)
	}
}
