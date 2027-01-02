//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"io"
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

// holdAfterFirstMatch lets the first object whose path contains marker through
// and holds every write of any other such object until it is cancelled. A HEAD
// or GET goes through, and doesn't count as the first: a resume HEADs each
// stored chunk it skips (#2201), as cmd's holdAfterFirstChunk lets through.
type holdAfterFirstMatch struct {
	next   http.RoundTripper
	marker string
	mu     sync.Mutex
	first  string
	held   int
}

func (h *holdAfterFirstMatch) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodHead && r.Method != http.MethodGet && strings.Contains(r.URL.Path, h.marker) {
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

func (h *holdAfterFirstMatch) heldRequests() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held
}

// modeFixture is an emulator bucket and the clients a mode test needs.
type modeFixture struct {
	ctx    context.Context
	bucket string
	region string
	cfg    aws.Config
	plain  *s3.Client
}

func newModeFixture(t *testing.T) *modeFixture {
	t.Helper()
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
	return &modeFixture{ctx: ctx, bucket: bucket, region: region, cfg: cfg,
		plain: s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = substrateURL != "" })}
}

func (f *modeFixture) client(rt http.RoundTripper) *s3.Client {
	return s3.NewFromConfig(f.cfg, func(o *s3.Options) {
		o.UsePathStyle = substrateURL != ""
		o.HTTPClient = &http.Client{Transport: rt}
	})
}

// keys lists the objects under prefix.
func (f *modeFixture) keys(t *testing.T, prefix string) []string {
	t.Helper()
	out, err := f.plain.ListObjectsV2(f.ctx, &s3.ListObjectsV2Input{Bucket: aws.String(f.bucket), Prefix: aws.String(prefix + "/")})
	require.NoError(t, err)
	var keys []string
	for _, o := range out.Contents {
		keys = append(keys, aws.ToString(o.Key))
	}
	return keys
}

// interruptAfterFirst runs p until the first object matching hold's marker is
// stored and another is held, then cancels it as SIGINT does in the CLI.
func interruptAfterFirst(t *testing.T, p *Pipeline, hold *holdAfterFirstMatch, src string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = runClosed(ctx, p, src)
	}()
	require.Eventually(t, func() bool { return hold.heldRequests() > 0 }, 30*time.Second, 10*time.Millisecond,
		"the first run must store one object and be holding the next")
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

// resumeConfig is the config `cargoship resume` builds from the saved state:
// the upload's settings, and nothing from a command line.
func resumeConfig(t *testing.T, base PipelineConfig, uploadID string) *PipelineConfig {
	t.Helper()
	st, err := resume.LoadState(uploadID)
	require.NoError(t, err, "the interrupted run must have saved its state")
	cfg := base
	cfg.ResumeMode, cfg.ResumeUploadID = true, uploadID
	ApplyUploadSettings(&cfg, st.Settings)
	return &cfg
}

// assertSingleModeNoOrphans checks that the final manifest stores every file
// in one mode (wantDirect) and that every object under the upload is a
// manifest or referenced by the final manifest.
func assertSingleModeNoOrphans(t *testing.T, f *modeFixture, prefix, uploadID string, wantDirect bool) {
	t.Helper()
	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	// An object counts as referenced only if a file entry points at it: a chunk
	// the manifest lists but no file is stored in is as orphaned as an object no
	// entry names. A direct entry's key is the full key; a chunk's is relative to
	// the prefix.
	fullKey := func(k string) string {
		if strings.HasPrefix(k, prefix+"/") {
			return k
		}
		return objectKeyFor(prefix, k)
	}
	referenced := map[string]bool{}
	var direct, chunked int
	for _, fe := range m.Files {
		referenced[fullKey(fe.S3Key)] = true
		if strings.Contains(fe.S3Key, "/files/") {
			direct++
		} else {
			chunked++
		}
	}
	if wantDirect {
		assert.Zero(t, chunked, "the upload started direct; %d of %d files were resumed into chunks", chunked, len(m.Files))
	} else {
		assert.Zero(t, direct, "the upload started chunked; %d of %d files were resumed as direct objects", direct, len(m.Files))
	}
	var orphans []string
	for _, k := range f.keys(t, prefix) {
		if !strings.Contains(k, "/manifest") && !referenced[k] {
			orphans = append(orphans, k)
		}
	}
	assert.Empty(t, orphans, "objects stored that no file entry points at (billed, never restored)")
}

// TestResume_KeepsChunkedMode pins #1282 in one direction: an upload packed
// into chunks (here as --direct-upload=false does it, on a tree small enough
// for automatic direct mode) and resumed the way `cargoship resume` rebuilds
// it was re-sent as direct objects. The stored chunks were left in the manifest
// with no file pointing at them, and the files went to uploads/<id>/files/.
func TestResume_KeepsChunkedMode(t *testing.T) {
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "a", 200, 40*1024) // small: automatic mode picks direct
	prefix := fmt.Sprintf("resume-mode-chunked-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
		},
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
	}

	hold := &holdAfterFirstMatch{next: http.DefaultTransport, marker: "/chunk-"}
	first := base
	first.S3Client = f.client(hold)
	RequireChunkedUpload(&first) // --direct-upload=false
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	interruptAfterFirst(t, p, hold, src)

	cfg := resumeConfig(t, base, uploadID)
	cfg.S3Client = f.plain
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	assertSingleModeNoOrphans(t, f, prefix, uploadID, false)
}

// TestResume_KeepsDirectMode is #1282 the other way: an upload forced direct
// (--force-direct-upload, on a tree automatic mode would pack) and resumed the
// way `cargoship resume` rebuilds it was packed into chunks, so the objects the
// first run stored under uploads/<id>/files/ were orphaned.
func TestResume_KeepsDirectMode(t *testing.T) {
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "b", 4, 6<<20) // 6 MiB average: automatic mode packs
	prefix := fmt.Sprintf("resume-mode-direct-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, DirectUploadWorkers: 1,
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	}

	hold := &holdAfterFirstMatch{next: http.DefaultTransport, marker: "/files/"}
	first := base
	first.S3Client = f.client(hold)
	first.ForceDirectUpload = true // --force-direct-upload
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	interruptAfterFirst(t, p, hold, src)

	cfg := resumeConfig(t, base, uploadID)
	cfg.S3Client = f.plain
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	assertSingleModeNoOrphans(t, f, prefix, uploadID, true)
}
