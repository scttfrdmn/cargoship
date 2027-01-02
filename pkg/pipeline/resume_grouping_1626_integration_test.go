//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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

// passChunks1626 lets the first n chunk objects through and holds every
// request for any other chunk until the request is cancelled: an upload that
// stored n chunks and is still sending the rest.
type passChunks1626 struct {
	next   http.RoundTripper
	n      int
	mu     sync.Mutex
	passed map[string]bool
	held   int // requests held for a chunk not let through
	stored int // chunks let through that S3 stored
}

func (p *passChunks1626) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Path, "/chunk-") {
		p.mu.Lock()
		hold := !p.passed[r.URL.Path] && len(p.passed) >= p.n
		if hold {
			p.held++
		} else {
			p.passed[r.URL.Path] = true
		}
		p.mu.Unlock()
		if hold {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		resp, err := p.next.RoundTrip(r)
		if err == nil && resp.StatusCode == http.StatusOK && r.Method == http.MethodPut {
			p.mu.Lock()
			p.stored++
			p.mu.Unlock()
		}
		return resp, err
	}
	return p.next.RoundTrip(r)
}

// ready reports that every chunk let through is stored and another is held.
func (p *passChunks1626) ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held > 0 && p.stored >= p.n
}

// TestUpload_ResumeOfSeveralDirectoriesSkipsTheStoredChunks pins #1626: the
// default "mixed" grouping ranged over a map of directories, so a resume of a
// tree of several directories grouped its files into other chunks than the
// interrupted run had, skipped almost none of the stored ones, uploaded them
// again and deleted the old ones. Every chunk the interrupted run stored is now
// skipped and kept.
//
// Put, Get, Head, List and Delete only.
func TestUpload_ResumeOfSeveralDirectoriesSkipsTheStoredChunks(t *testing.T) {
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
	pass := &passChunks1626{next: http.DefaultTransport, n: 3, passed: map[string]bool{}}
	held := s3.NewFromConfig(cfg, pathStyle, func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: pass} })

	// 8 directories of 30 files of 200 KiB each. A chunk is at least 5 MiB
	// (S3's multipart minimum), so it holds 25 files: it starts in one
	// directory and ends in the next, and which files it holds depends on the
	// order the directories are taken in. That makes about ten chunks.
	src := t.TempDir()
	for d := range 8 {
		writePrefixedFiles(t, filepath.Join(src, fmt.Sprintf("dir-%d", d)), "f", 30, 200*1024)
	}
	prefix := fmt.Sprintf("resume-grouping-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })

	newPipeline := func(client *s3.Client, resumeRun bool) *Pipeline {
		t.Helper()
		cfg := &PipelineConfig{
			ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
			S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
			UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
			UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
			PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
			CleanupOnFailure: true, SourcePath: src, DirectUploadMaxFiles: 1,
			ChunkingConfig: &chunking.ChunkingConfig{
				Workers: 2, AvailableMemory: 1 << 30,
				TargetChunkSize: 5 << 20, MinChunkSize: 5 << 20, MaxChunkSize: 5 << 20,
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

	runCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = runClosed(runCtx, newPipeline(held, false), src)
	}()
	require.Eventually(t, pass.ready, 15*time.Second, 10*time.Millisecond,
		"the test needs %d chunks stored and one to hold, or the run just finishes", pass.n)
	interrupt()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}

	pm, err := manifest.DownloadPartialManifestFromS3(ctx, plain, bucket, prefix, uploadID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(pm.Chunks), pass.n, "the interrupted run must record the chunks it stored")
	stored := make([]string, 0, len(pm.Chunks))
	for _, c := range pm.Chunks {
		stored = append(stored, objectKeyFor(prefix, c.S3Key))
	}

	r, err := runClosed(ctx, newPipeline(plain, true), src)
	require.NoError(t, err)
	require.True(t, r.Success, "resume errors: %v", r.Errors)
	assert.Equal(t, len(pm.Chunks), r.ChunksSkipped,
		"every chunk the interrupted run stored must be skipped, not uploaded again")
	for _, key := range stored {
		_, err := plain.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		assert.NoError(t, err, "a stored chunk must be kept, not replaced (%s)", key)
	}
	m, err := manifest.DownloadFromS3(ctx, plain, bucket, prefix, uploadID)
	require.NoError(t, err)
	assert.Len(t, m.Files, 240)
}
