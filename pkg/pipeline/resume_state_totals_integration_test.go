//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUpload_InterruptedStateRecordsTotals pins #1438. The local resume state
// an interrupted upload leaves recorded zero total files and bytes, since
// nothing set them, and counted the files and bytes of chunks that failed or
// were cancelled as completed. So upload never offered to resume
// (ShouldPromptForResume was always false), resume's budget gate checked
// nothing, and the state claimed more stored than S3 held. The totals are now
// the scan's, and only stored files count.
//
// Put, Get, Head, List and Delete only.
func TestUpload_InterruptedStateRecordsTotals(t *testing.T) {
	bucket := os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	require.NoError(t, err)
	pathStyle := func(o *s3.Options) { o.UsePathStyle = substrateURL != "" }
	plain := s3.NewFromConfig(cfg, pathStyle)
	hold := &holdChunksAfterFirst{next: http.DefaultTransport}
	held := s3.NewFromConfig(cfg, pathStyle, func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: hold} })

	const files, size = 200, 40 * 1024
	src := t.TempDir()
	writePrefixedFiles(t, src, "t", files, size)
	prefix := fmt.Sprintf("resume-totals-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })

	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
		UseRealS3: true, S3Client: held, S3PartSize: 5 * 1024 * 1024,
		UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		CleanupOnFailure: true,
		SourcePath:       src, DirectUploadMaxFiles: 1,
		// 5 MiB chunks, the smallest the chunker makes: two of them.
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 5 << 20, MinChunkSize: 5 << 20, MaxChunkSize: 5 << 20,
		},
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
	})
	require.NoError(t, err)

	runCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = runClosed(runCtx, p, src)
	}()
	require.Eventually(t, func() bool { return hold.heldRequests() > 0 }, 15*time.Second, 10*time.Millisecond,
		"the test needs a second chunk to hold, or the run just finishes")
	require.Eventually(t, func() bool { _, err := resume.LoadState(uploadID); return err == nil }, 15*time.Second, 20*time.Millisecond)
	interrupt()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}

	st, err := resume.LoadState(uploadID)
	require.NoError(t, err)
	pm, err := manifest.DownloadPartialManifestFromS3(ctx, plain, bucket, prefix, uploadID)
	require.NoError(t, err)
	var storedFiles int64
	for _, c := range pm.Chunks {
		storedFiles += int64(c.FileCount)
	}
	require.Positive(t, storedFiles)

	assert.Equal(t, int64(files), st.TotalFiles, "TotalFiles must be the files the scan found")
	assert.Equal(t, int64(files*size), st.TotalBytes, "TotalBytes must be the bytes the scan found")
	assert.Equal(t, storedFiles, st.CompletedFiles, "CompletedFiles must count only the files of stored chunks")
	assert.Equal(t, storedFiles*size, st.CompletedBytes, "CompletedBytes must count only the bytes of stored files")
	assert.False(t, st.IsComplete(), "an interrupted upload is not complete")
	assert.True(t, resume.ShouldPromptForResume(st), "upload must offer to resume it (progress %.1f%%)", st.Progress())
}
