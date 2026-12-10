//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_AReplacedChunkBooksItsEarlyDeletion pins #2049 item 1. A
// resume that finds a file of a chunk it stored changed since stores that
// chunk's files again, and deletes the stored chunk once its manifest is
// stored (deleteReplaced, #1959). S3 bills a chunk deleted from GLACIER_IR
// for the rest of its 90 days, and nothing booked that, as nothing booked
// the sweep's deletions before #2043: the record counted only what the
// manifest names. The record counts the replaced chunk now, and a deletion
// closes it, booking the rest of the minimum, as `cargoship delete` does.
// #2110 item 3: it closes what S3 stored of the chunk, which its entry
// records, not its files' bytes, which it closed before.
func TestResume_AReplacedChunkBooksItsEarlyDeletion(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-replaced-early-2049-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.ProjectID, cfg.S3StorageClass = "replacedproj", "GLACIER_IR"
	})
	runBudgetCmd(t, "set", "replacedproj", "--volume", "1")
	ctx := context.Background()
	partial, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.NotEmpty(t, partial.Chunks, "the interrupted run stored a chunk")
	replaced := partial.Chunks[0]
	var victim string
	var chunkBytes int64
	for _, f := range partial.Files {
		if f.S3Key != replaced.S3Key {
			continue
		}
		chunkBytes += f.Size
		if victim == "" {
			victim = f.Path
		}
	}
	require.NotEmpty(t, victim, "the stored chunk holds a file")
	path := filepath.FromSlash(victim)
	if !filepath.IsAbs(path) {
		path = filepath.Join(src, path)
	}
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test 2049 changed since the run stored it\n"), 0o600))
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(path, later, later))
	key := manifest.NormalizePrefix(prefix) + "/" + replaced.S3Key
	head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err, "the stored chunk, before the resume replaces it")
	stored := aws.ToInt64(head.ContentLength)
	require.NotEqual(t, chunkBytes, stored, "its files compress, so what S3 stores of it isn't their bytes")

	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	_, err = e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	var notFound *types.NotFound
	require.True(t, errors.As(err, &notFound), "the replaced chunk is deleted: %v", err)
	assert.Contains(t, out, "Budget store: closed 1 accrual entry of the objects the resume removed, booking $")

	cargoconfig.ClearGlobalCache()
	entries := ledgerEntriesOf(t, id)
	require.Len(t, entries, 1, "the upload's one class")
	en := entries[0]
	assert.Equal(t, cargoconfig.StorageClass("GLACIER_IR"), en.Class)
	require.Len(t, en.Closes, 1, "the replaced chunk's deletion is closed")
	c := en.Closes[0]
	assert.False(t, c.Whole)
	assert.Equal(t, cost.CloseDelete, c.Reason)
	assert.Equal(t, stored, c.StoredBytes, "what S3 stored of the replaced chunk, not its files' bytes (#2110 item 3)")
	assert.Equal(t, int64(1), c.Objects, "the replaced chunk")
	booked := en.Cost(en.Start, en.Start.AddDate(1, 0, 0))
	assert.Positive(t, booked.EarlyDeletion.ListCost, "GLACIER_IR deleted at once books the rest of its 90 days")
}

// TestResume_ALegacyRootsLeftoversAreSwept pins #2049 item 2. A resume
// state saved before #1012 can carry the prefix "p/", so its runs store
// their chunks at p//uploads/<id>/…, which S3 keeps apart from
// p/uploads/<id>/…. The sweep listed only the latter, so what a stopped run
// left under the former stayed, billed and named nowhere. It sweeps both
// roots now, and keeps the manifest's own chunks there.
func TestResume_ALegacyRootsLeftoversAreSwept(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-sweep-legacy-2049-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.S3Prefix = prefix + "/" })
	state, err := resume.LoadState(id)
	require.NoError(t, err)
	require.Equal(t, prefix+"/", state.Prefix, "the state carries the prefix as typed, as one before #1012 does")
	legacy := prefix + "//uploads/" + id + "/"
	require.NotEmpty(t, e.keys(t, prefix+"/"), "the interrupted run stored its chunks under %s", legacy)

	ctx := context.Background()
	leftover := legacy + "shard-1/chunk-999.tar.zst"
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(leftover),
		Body: bytes.NewReader(bytes.Repeat([]byte("cargoship-test 2049 leftover\n"), 100))})
	require.NoError(t, err)
	mpu := legacy + "shard-0/chunk-997.tar.zst"
	open, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(mpu)})
	require.NoError(t, err)
	_, err = e.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(e.bucket), Key: aws.String(mpu),
		UploadId: open.UploadId, PartNumber: aws.Int32(1), Body: strings.NewReader("cargoship-test 2049 part")})
	require.NoError(t, err)
	sweepEndpoint(t, "2026-01-01T00:00:00.000Z", false, false) // as if the run stopped long ago

	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	assert.Contains(t, out, "🧹 Removed 1 object (2.8 KiB) and 1 open multipart upload (24 B of parts) that a "+
		"stopped run left under upload "+id+", which no manifest names")

	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	_, err = e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(leftover)})
	var notFound *types.NotFound
	assert.True(t, errors.As(err, &notFound), "the stopped run's object is deleted: %v", err)
	assert.NotContains(t, e.openMultipartKeys(t, prefix), mpu, "its open multipart upload is aborted")
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.NotEmpty(t, m.Chunks)
	for _, c := range m.Chunks {
		_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(prefix + "//" + c.S3Key)})
		assert.NoError(t, err, "the manifest's chunk %s is kept", c.S3Key)
	}
}
