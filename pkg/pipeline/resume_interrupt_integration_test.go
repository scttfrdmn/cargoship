//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// holdChunksAfterFirst lets the first chunk object through and holds every
// request for any other chunk until the request is cancelled: an upload that
// stored one chunk and is still sending the rest.
type holdChunksAfterFirst struct {
	next  http.RoundTripper
	mu    sync.Mutex
	first string
	held  int // requests held for a chunk other than the first
}

func (h *holdChunksAfterFirst) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Path, "/chunk-") {
		h.mu.Lock()
		if h.first == "" {
			h.first = r.URL.Path
		}
		hold := h.first != r.URL.Path
		if hold {
			h.held++
		}
		h.mu.Unlock()
		if hold {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
	}
	return h.next.RoundTrip(r)
}

func (h *holdChunksAfterFirst) heldRequests() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held
}

func (h *holdChunksAfterFirst) firstKey(bucket string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return objectKeyFromPath(h.first, bucket, substrateURL != "")
}

// objectKeyFromPath returns the object key a request for urlPath addresses.
// A path-style request (the emulator) puts the bucket first, "/bucket/key";
// a virtual-hosted one (real S3) carries only "/key" (#1371: stripping
// "/bucket/" alone left real S3's keys with a leading "/").
func objectKeyFromPath(urlPath, bucket string, pathStyle bool) string {
	if pathStyle {
		return strings.TrimPrefix(urlPath, "/"+bucket+"/")
	}
	return strings.TrimPrefix(urlPath, "/")
}

// TestUpload_InterruptKeepsResumeState pins #1244. The local resume state and
// the S3 partial manifest were written only by 30-second tickers, so a run
// killed in its first 30 s left neither, and an interrupt cleaned up the stored
// chunks besides. Both are now saved as soon as the first chunk lands, and an
// interrupted run (its context cancelled, as SIGINT does in the CLI) keeps its
// chunks, the partial manifest and the local state, so --resume can continue.
//
// Put, Get, Head, List and Delete only.
func TestUpload_InterruptKeepsResumeState(t *testing.T) {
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

	src := t.TempDir()
	writePrefixedFiles(t, src, "a", 200, 40*1024)
	prefix := fmt.Sprintf("resume-interrupt-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.DeleteState(uploadID) })

	newPipeline := func(client *s3.Client, resumeRun bool) *Pipeline {
		t.Helper()
		cfg := &PipelineConfig{
			ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
			S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
			UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
			UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
			// The tickers never fire during the test: any save is the first-chunk one.
			PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
			CleanupOnFailure: true, // as `cargoship upload` runs
			SourcePath:       src, DirectUploadMaxFiles: 1,
			ChunkingConfig: &chunking.ChunkingConfig{
				Workers: 2, AvailableMemory: 1 << 30,
				TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
			},
			EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
		}
		if resumeRun {
			cfg.ResumeMode, cfg.ResumeUploadID = true, uploadID
		}
		p, err := NewPipeline(cfg)
		require.NoError(t, err)
		return p
	}
	p := newPipeline(held, false)

	exists := func(key string) bool {
		_, err := plain.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		return err == nil
	}
	partialKey := manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ)
	stateSaved := func() bool { _, err := resume.LoadState(uploadID); return err == nil }

	runCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	done := make(chan struct{})
	var result *Result
	go func() {
		defer close(done)
		result, _ = p.Run(runCtx, src)
	}()

	// One chunk is stored and the rest are held, so the run is still going.
	require.Eventually(t, func() bool { return hold.heldRequests() > 0 }, 15*time.Second, 10*time.Millisecond,
		"the test needs a second chunk to hold, or the run just finishes")
	assert.Eventually(t, func() bool { return exists(partialKey) && stateSaved() }, 15*time.Second, 20*time.Millisecond,
		"the partial manifest and the local state must be saved once the first chunk lands, not at the first 30 s tick")

	interrupt()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	require.NotNil(t, result)
	assert.False(t, result.Success, "an interrupted run is not a successful upload")

	first := hold.firstKey(bucket)
	require.NotEmpty(t, first)
	assert.True(t, exists(first), "the interrupt must not delete the chunk it stored (%s)", first)
	assert.True(t, exists(partialKey), "the interrupt must keep the partial manifest that records it")
	assert.True(t, stateSaved(), "the interrupt must keep the local resume state")
	assert.False(t, exists(manifest.UploadKey(prefix, uploadID, manifest.ManifestFileNameGZ)), "no final manifest")

	if exists(partialKey) {
		pm, err := manifest.DownloadPartialManifestFromS3(ctx, plain, bucket, prefix, uploadID)
		require.NoError(t, err)
		var recorded bool
		for _, c := range pm.Chunks {
			recorded = recorded || objectKeyFor(prefix, c.S3Key) == first
		}
		assert.True(t, recorded, "the partial manifest must record the stored chunk")
	}

	// --resume continues from there: the stored chunk is skipped, and the
	// upload completes.
	r, err := newPipeline(plain, true).Run(ctx, src)
	require.NoError(t, err)
	require.True(t, r.Success, "resume errors: %v", r.Errors)
	assert.Positive(t, r.ChunksSkipped, "the chunk the interrupted run stored must not be sent again")
	m, err := manifest.DownloadFromS3(ctx, plain, bucket, prefix, uploadID)
	require.NoError(t, err)
	assert.Len(t, m.Files, 200)
	// The completed upload leaves no resume state, or the next --resume would
	// find it and refuse the completed upload.
	assert.False(t, stateSaved(), "a completed resume must remove the interrupted run's state")
}

// TestUpload_FailedRunCleanupRemovesResumeState: a fresh run that fails is
// cleaned up (its chunks and partial manifest deleted), so it must not leave
// the local state it saved after its first chunk, which would offer to resume
// an upload with nothing left to resume (#1244).
func TestUpload_FailedRunCleanupRemovesResumeState(t *testing.T) {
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
	failing := &failOneChunk{next: http.DefaultTransport}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = substrateURL != ""
		o.HTTPClient = &http.Client{Transport: failing}
	})

	src := t.TempDir()
	writePrefixedFiles(t, src, "a", 200, 40*1024)
	prefix := fmt.Sprintf("resume-fail-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.DeleteState(uploadID) })
	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
		UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
		UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		CleanupOnFailure: true, SourcePath: src, DirectUploadMaxFiles: 1,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
		},
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
	})
	require.NoError(t, err)
	r, err := p.Run(ctx, src)
	require.NoError(t, err)
	require.False(t, r.Success)
	require.Greater(t, r.ChunksUploaded, len(r.FailedJobs), "some chunks must have been stored, so the state was saved")
	_, err = resume.LoadState(uploadID)
	assert.Error(t, err, "a cleaned-up run must leave no resume state")
}

// slowPartialManifest delays every partial-manifest request, so a save started
// on the first chunk is still in flight when a small upload completes.
type slowPartialManifest struct {
	next  http.RoundTripper
	delay time.Duration
}

func (s *slowPartialManifest) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Path, "manifest.partial") {
		time.Sleep(s.delay)
	}
	return s.next.RoundTrip(r)
}

// TestUpload_CompletedRunLeavesNoResumeState pins the race the first-chunk save
// opened (#1244): the save started when the first chunk landed could finish
// after the completed upload deleted the partial manifest and the local state,
// leaving both behind. The next `upload --resume` then found the state and
// refused the completed upload. The savers are now stopped, and an in-flight
// save waited for, before the final manifest is written.
func TestUpload_CompletedRunLeavesNoResumeState(t *testing.T) {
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
	slow := s3.NewFromConfig(cfg, pathStyle, func(o *s3.Options) {
		o.HTTPClient = &http.Client{Transport: &slowPartialManifest{next: http.DefaultTransport, delay: 300 * time.Millisecond}}
	})

	src := t.TempDir()
	writePrefixedFiles(t, src, "a", 4, 40*1024)
	prefix := fmt.Sprintf("resume-race-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.DeleteState(uploadID) })
	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
		UseRealS3: true, S3Client: slow, S3PartSize: 5 * 1024 * 1024,
		UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		CleanupOnFailure: true, SourcePath: src, DirectUploadMaxFiles: 1,
		EnableMultiPrefix: true, ShardCount: 1, WorkersPerPrefix: 1,
	})
	require.NoError(t, err)
	r, err := p.Run(ctx, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)

	time.Sleep(time.Second) // longer than the delayed save: anything it would write has landed
	_, err = plain.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket),
		Key: aws.String(manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ))})
	assert.Error(t, err, "a completed upload must leave no partial manifest")
	_, err = resume.LoadState(uploadID)
	assert.Error(t, err, "a completed upload must leave no resume state")
}

// TestObjectKeyFromPath pins #1371: the held-chunk key must be the bare object
// key under both URL styles, or the real-S3 lane looks up "/prefix/…".
func TestObjectKeyFromPath(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		pathStyle bool
		want      string
	}{
		{"path style (emulator)", "/b/p/uploads/u/shard-1/chunk-1.tar.zst", true, "p/uploads/u/shard-1/chunk-1.tar.zst"},
		{"virtual hosted (real S3)", "/p/uploads/u/shard-1/chunk-1.tar.zst", false, "p/uploads/u/shard-1/chunk-1.tar.zst"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, objectKeyFromPath(tt.path, "b", tt.pathStyle))
		})
	}
}
