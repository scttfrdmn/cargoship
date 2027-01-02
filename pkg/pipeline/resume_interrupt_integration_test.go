//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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

// requestObjectKey returns the object key of bucket that req addresses, in
// either style, told by its host: a virtual-hosted request (real S3) is
// sent to "<bucket>.<endpoint>", and its path is the key; a path-style one
// (the emulator) to the endpoint, with the bucket the path's first segment
// (#2602). The key is URL.Path's, which is decoded.
func requestObjectKey(req *http.Request, bucket string) string {
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	return objectKeyFromPath(req.URL.Path, bucket, !strings.HasPrefix(host, bucket+"."))
}

// virtualHostedEmulator is the endpoint and transport a client uses to
// address the emulator as real S3 is addressed, virtual-hosted, so that a
// transport that takes a request's key runs in real S3's style on the
// emulator too (#2602). Without path style, the SDK sends each request to
// "<bucket>.localhost:<port>", which the emulator takes the bucket of; the
// transport dials every host at the emulator's address.
func virtualHostedEmulator(t *testing.T) (string, http.RoundTripper) {
	t.Helper()
	u, err := url.Parse(substrateURL)
	require.NoError(t, err)
	dial := http.DefaultTransport.(*http.Transport).Clone()
	dial.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	}
	return "http://localhost:" + u.Port(), dial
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
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })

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
		result, _ = runClosed(runCtx, p, src)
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
	r, err := runClosed(ctx, newPipeline(plain, true), src)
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
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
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
	r, err := runClosed(ctx, p, src)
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
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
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
	r, err := runClosed(ctx, p, src)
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

// TestRequestObjectKey pins #2602: a transport takes the key a request
// addresses in either style, told by its host. Taking it as path-style
// alone cut real S3's first key segment, the dataset prefix, off.
func TestRequestObjectKey(t *testing.T) {
	const bucket = "cargoship-test-bucket"
	const key = "dataset-names-2381-1/uploads/u/manifest.json.gz"
	tests := []struct {
		name string
		url  string
		want string
	}{
		{"path style (emulator)", "http://127.0.0.1:4566/" + bucket + "/" + key, key},
		{"path style, a named endpoint", "https://s3.us-west-2.amazonaws.com/" + bucket + "/" + key, key},
		{"virtual hosted (real S3)", "https://" + bucket + ".s3.us-west-2.amazonaws.com/" + key, key},
		{"virtual hosted, a custom endpoint", "http://" + bucket + ".localhost:4566/" + key, key},
		{"an encoded key, decoded", "https://" + bucket + ".s3.us-west-2.amazonaws.com/p/a%20b%2Bc.txt", "p/a b+c.txt"},
		{"an encoded key, path style", "http://127.0.0.1:4566/" + bucket + "/p/a%20b%2Bc.txt", "p/a b+c.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tt.url, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, requestObjectKey(req, bucket))
		})
	}
}
