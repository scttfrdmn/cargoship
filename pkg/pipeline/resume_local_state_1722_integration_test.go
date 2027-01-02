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

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// newChunksOnly1722 lets a chunk object through when it is a skipped one's or
// while fewer than n new chunks have been stored, and holds every other
// request for a chunk until the request is cancelled: a run that stored n
// chunks and is still sending the rest.
type newChunksOnly1722 struct {
	next   http.RoundTripper
	n      int
	mu     sync.Mutex
	passed map[string]bool
	held   int
	stored int
}

func (h *newChunksOnly1722) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.Contains(r.URL.Path, "/chunk-") || r.Method != http.MethodPut {
		return h.next.RoundTrip(r)
	}
	h.mu.Lock()
	hold := !h.passed[r.URL.Path] && len(h.passed) >= h.n
	if hold {
		h.held++
	} else {
		h.passed[r.URL.Path] = true
	}
	h.mu.Unlock()
	if hold {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	resp, err := h.next.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusOK {
		h.mu.Lock()
		h.stored++
		h.mu.Unlock()
	}
	return resp, err
}

// ready reports that n chunks are stored and another is held.
func (h *newChunksOnly1722) ready() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held > 0 && h.stored >= h.n
}

// TestUpload_ResumedRunSavesLocalState pins #1722: a resumed run saved no
// local resume state (EnableLocalState was on only outside ResumeMode), so
// after it was interrupted too, `resume list` and the prompt's <1% rule read
// the first run's progress, however far the resumed run got, and the
// interrupt message said a resume state was saved that wasn't.
//
// Put, Get, Head, List and Delete only.
func TestUpload_ResumedRunSavesLocalState(t *testing.T) {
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
	heldClient := func(h *newChunksOnly1722) *s3.Client {
		return s3.NewFromConfig(cfg, pathStyle, func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: h} })
	}

	// 240 files of 200 KiB in one directory: chunks of 5 MiB (S3's multipart
	// minimum) hold 25 files each, about ten chunks.
	src := t.TempDir()
	writePrefixedFiles(t, src, "f", 240, 200*1024)
	prefix := fmt.Sprintf("resume-local-state-%d", time.Now().UnixNano())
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
	// storedFiles is the files p's result loop has counted stored, which a
	// state save records as completed.
	storedFiles := func(p *Pipeline) int64 {
		p.progress.mu.RLock()
		defer p.progress.mu.RUnlock()
		return p.progress.progress.StoredFiles
	}
	// interruptOnce runs p until h has stored its chunks and holds another,
	// and p has counted more than counted files stored, then cancels it, as
	// SIGINT does. h counts a chunk stored once its PUT's response is back,
	// before the uploader sends the job on: an interrupt then dropped the job
	// uncounted, and the state recorded none of its files (2 runs in 20 at
	// -cpu=1).
	interruptOnce := func(p *Pipeline, h *newChunksOnly1722, counted int64) *Result {
		t.Helper()
		runCtx, interrupt := context.WithCancel(ctx)
		defer interrupt()
		done := make(chan *Result, 1)
		go func() {
			r, _ := runClosed(runCtx, p, src)
			done <- r
		}()
		require.Eventually(t, func() bool { return h.ready() && storedFiles(p) > counted }, 30*time.Second, 10*time.Millisecond,
			"the test needs %d chunks stored and counted and one to hold, or the run just finishes", h.n)
		interrupt()
		select {
		case r := <-done:
			require.NotNil(t, r)
			require.True(t, r.Interrupted)
			return r
		case <-time.After(30 * time.Second):
			t.Fatal("Run did not return after its context was cancelled")
			return nil
		}
	}

	// The first run stores 1 chunk.
	h1 := &newChunksOnly1722{next: http.DefaultTransport, n: 1, passed: map[string]bool{}}
	interruptOnce(newPipeline(heldClient(h1), false), h1, 0)
	first, err := resume.LoadState(uploadID)
	require.NoError(t, err, "the interrupted run saves its local state")
	require.Positive(t, first.CompletedFiles)

	// The resumed run skips that chunk and stores 3 more before it is
	// interrupted too.
	h := &newChunksOnly1722{next: http.DefaultTransport, n: 3, passed: map[string]bool{}}
	interruptOnce(newPipeline(heldClient(h), true), h, first.CompletedFiles)
	second, err := resume.LoadState(uploadID)
	require.NoError(t, err)
	assert.Greater(t, second.CompletedFiles, first.CompletedFiles,
		"the local state must record the resumed run's progress, not the first run's")
	assert.Greater(t, second.CompletedBytes, first.CompletedBytes)
	assert.True(t, second.LastSave.After(first.LastSave), "the resumed run saves the state")
	assert.True(t, second.StartTime.Equal(first.StartTime), "it is the upload's own state, started by the first run")
	assert.Equal(t, first.Settings, second.Settings, "the settings the upload started with are kept")

	// And a resumed run interrupted before it stored anything new doesn't
	// count less than the state records.
	idle := &newChunksOnly1722{next: http.DefaultTransport, n: 0, passed: map[string]bool{}}
	interruptOnce(newPipeline(heldClient(idle), true), idle, -1)
	third, err := resume.LoadState(uploadID)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, third.CompletedFiles, second.CompletedFiles, "a save never counts less than the state records")
	assert.GreaterOrEqual(t, third.TotalFiles, second.TotalFiles)

	// The upload completes from there, and removes the state.
	done, err := runClosed(ctx, newPipeline(plain, true), src)
	require.NoError(t, err)
	require.True(t, done.Success, "resume errors: %v", done.Errors)
	assert.False(t, resume.StateExists(uploadID), "a completed upload removes its state")
}
