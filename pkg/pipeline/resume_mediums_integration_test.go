//go:build integration

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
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

// resumeMediumsEnv is the bucket, region and plain client the #1439 tests use,
// and a client whose requests go through rt.
type resumeMediumsEnv struct {
	bucket, region string
	plain          *s3.Client
	cfg            aws.Config
}

func newResumeMediumsEnv(t *testing.T) *resumeMediumsEnv {
	t.Helper()
	bucket := os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	cfg, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(region))
	require.NoError(t, err)
	e := &resumeMediumsEnv{bucket: bucket, region: region, cfg: cfg}
	e.plain = e.client(nil)
	return e
}

func (e *resumeMediumsEnv) client(rt http.RoundTripper) *s3.Client {
	return s3.NewFromConfig(e.cfg, func(o *s3.Options) {
		o.UsePathStyle = substrateURL != ""
		if rt != nil {
			o.HTTPClient = &http.Client{Transport: rt}
		}
	})
}

func (e *resumeMediumsEnv) exists(t *testing.T, key string) bool {
	t.Helper()
	_, err := e.plain.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	return err == nil
}

// pipelineConfig is the chunked, multi-prefix config `cargoship upload` runs,
// with tickers that never fire during a test.
func (e *resumeMediumsEnv) pipelineConfig(client *s3.Client, src, prefix, uploadID string, shards int) *PipelineConfig {
	return &PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: e.bucket, S3Prefix: prefix, S3Region: e.region,
		UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
		UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		CleanupOnFailure: true, SourcePath: src, DirectUploadMaxFiles: 1,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
		},
		EnableMultiPrefix: true, ShardCount: shards, WorkersPerPrefix: 2,
	}
}

// interruptAfterFirstChunk runs p until it has stored one chunk, saved the
// partial manifest that records it, and is holding the next, then cancels it,
// as SIGINT does in the CLI.
func (e *resumeMediumsEnv) interruptAfterFirstChunk(t *testing.T, p *Pipeline, hold *holdChunksAfterFirst, src string) *Result {
	t.Helper()
	runCtx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	done := make(chan struct{})
	var result *Result
	go func() {
		defer close(done)
		result, _ = runClosed(runCtx, p, src)
	}()
	require.Eventually(t, func() bool { return hold.heldRequests() > 0 }, 15*time.Second, 10*time.Millisecond,
		"the test needs a second chunk to hold, or the run just finishes")
	partial := manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, manifest.PartialManifestFileNameGZ)
	require.Eventually(t, func() bool { return e.exists(t, partial) }, 15*time.Second, 20*time.Millisecond,
		"the partial manifest is saved once the first chunk lands")
	interrupt()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	require.NotNil(t, result)
	require.True(t, result.Interrupted)
	return result
}

// TestResume_KeepsTheUploadsShardCount pins #1439: `upload --resume` computes
// the shard count again (automatically, or from --shard-count), and it can
// differ from the interrupted run's, on another host with more cores. The
// resumed run wrote its new chunks to shards at or above the shard count its
// partial manifest records, so the final manifest failed verify with "invalid
// shard ID". A resume now uses the count the upload started with.
//
// Put, Get, Head, List and Delete only.
func TestResume_KeepsTheUploadsShardCount(t *testing.T) {
	e := newResumeMediumsEnv(t)
	ctx := context.Background()
	hold := &holdChunksAfterFirst{next: http.DefaultTransport}

	src := t.TempDir()
	writePrefixedFiles(t, src, "a", 200, 40*1024)
	prefix := fmt.Sprintf("resume-shards-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })

	// Started with --shard-count 1 and resumed without it, so the resuming run
	// picks its own count. With one shard, every new chunk numbered above the
	// stored one lands in a shard the partial manifest doesn't have.
	p, err := NewPipeline(e.pipelineConfig(e.client(hold), src, prefix, uploadID, 1))
	require.NoError(t, err)
	e.interruptAfterFirstChunk(t, p, hold, src)

	cfg := e.pipelineConfig(e.plain, src, prefix, uploadID, 9) // the resuming host picks 9
	cfg.ResumeMode, cfg.ResumeUploadID = true, uploadID
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "resume errors: %v", r.Errors)
	require.Positive(t, r.ChunksUploaded, "the resumed run must store new chunks")

	m, err := manifest.DownloadFromS3(ctx, e.plain, e.bucket, prefix, uploadID)
	require.NoError(t, err)
	assert.Equal(t, 1, m.ShardCount, "a resume keeps the upload's shard count")
	for _, c := range m.Chunks {
		assert.Less(t, c.ShardID, m.ShardCount, "chunk %d (%s) is in a shard the manifest doesn't have", c.ID, c.S3Key)
	}
	v := manifest.NewValidator(m).Validate()
	assert.True(t, v.Valid, "the resumed upload's manifest must validate:\n%s", v.Summary())
}

// finalManifestPutCancels cancels the run when the final manifest's PUT is
// sent, as a SIGINT that lands then does. With deliver, the PUT reaches S3 and
// only its response is lost; without, it never arrives.
type finalManifestPutCancels struct {
	next    http.RoundTripper
	cancel  context.CancelFunc
	deliver bool
	hit     atomic.Int64
}

func (f *finalManifestPutCancels) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ) {
		return f.next.RoundTrip(r)
	}
	f.hit.Add(1)
	if f.deliver {
		resp, err := f.next.RoundTrip(r)
		if err == nil {
			_ = resp.Body.Close()
		}
	}
	f.cancel()
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// TestUpload_SignalDuringFinalManifestIsAnInterrupt pins #1439: a signal that
// lands while the final manifest is being written failed the write, and the run
// treated that as a failed upload, not an interrupted one. Cleanup then ran on
// the cancelled context, so every delete failed, and the local resume state was
// removed anyway; the CLI still exited 130 and said the state was kept. The run
// is now interrupted, keeps its chunks, partial manifest and local state, and a
// resume completes it.
//
// Put, Get, Head, List and Delete only.
func TestUpload_SignalDuringFinalManifestIsAnInterrupt(t *testing.T) {
	e := newResumeMediumsEnv(t)
	ctx := context.Background()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	rt := &finalManifestPutCancels{next: http.DefaultTransport, cancel: cancel}

	src := t.TempDir()
	writePrefixedFiles(t, src, "a", 20, 40*1024)
	prefix := fmt.Sprintf("signal-manifest-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })

	p, err := NewPipeline(e.pipelineConfig(e.client(rt), src, prefix, uploadID, 4))
	require.NoError(t, err)
	r, _ := runClosed(runCtx, p, src)
	require.NotNil(t, r)
	require.Positive(t, rt.hit.Load(), "the run must have reached the final manifest write")

	assert.False(t, r.Success)
	assert.True(t, r.Interrupted, "a signal during the final manifest write is an interrupt, not a failure")
	// #3160: and S3 may yet store the write it got and didn't answer, so
	// the run says so, for a caller not to advise deleting the upload.
	var mayLand *ManifestWriteInterruptedError
	assert.True(t, errors.As(errors.Join(r.Errors...), &mayLand), "errors: %v", r.Errors)
	_, serr := resume.LoadState(uploadID)
	assert.NoError(t, serr, "the interrupted run must keep its local resume state")
	assert.True(t, e.exists(t, manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ)),
		"the interrupted run must keep the partial manifest")
	require.NotEmpty(t, r.UploadedKeys)
	for _, k := range r.UploadedKeys {
		assert.True(t, e.exists(t, objectKeyFor(prefix, k)), "the chunk %s must be kept", k)
	}

	cfg := e.pipelineConfig(e.plain, src, prefix, uploadID, 4)
	cfg.ResumeMode, cfg.ResumeUploadID = true, uploadID
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err = runClosed(ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "resume errors: %v", r.Errors)
	m, err := manifest.DownloadFromS3(ctx, e.plain, e.bucket, prefix, uploadID)
	require.NoError(t, err)
	assert.Len(t, m.Files, 20)
}

// TestUpload_SignalAfterFinalManifestStoredCompletes is the other half of
// #1439's signal: the final manifest reached S3 and only the response was lost
// to the signal. The upload is complete, so it reports success and leaves no
// partial manifest or local state behind for a resume to trip over.
func TestUpload_SignalAfterFinalManifestStoredCompletes(t *testing.T) {
	e := newResumeMediumsEnv(t)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &finalManifestPutCancels{next: http.DefaultTransport, cancel: cancel, deliver: true}

	src := t.TempDir()
	writePrefixedFiles(t, src, "a", 20, 40*1024)
	prefix := fmt.Sprintf("signal-stored-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })

	p, err := NewPipeline(e.pipelineConfig(e.client(rt), src, prefix, uploadID, 4))
	require.NoError(t, err)
	r, _ := runClosed(runCtx, p, src)
	require.NotNil(t, r)
	require.Positive(t, rt.hit.Load())

	assert.True(t, r.Success, "the final manifest is stored, so the upload completed: %v", r.Errors)
	assert.True(t, e.exists(t, manifest.UploadKey(prefix, uploadID, manifest.ManifestFileNameGZ)))
	assert.False(t, e.exists(t, manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ)),
		"a completed upload leaves no partial manifest")
	_, serr := resume.LoadState(uploadID)
	assert.Error(t, serr, "a completed upload leaves no resume state")
}

// TestResume_NoSavedProgressRemovesTheState pins #1439: a resume that found no
// saved progress ran a fresh upload under the interrupted run's ID, and the
// completed upload left that run's state behind, so the next `upload --resume`
// exited 1 refusing the completed upload.
func TestResume_NoSavedProgressRemovesTheState(t *testing.T) {
	e := newResumeMediumsEnv(t)
	ctx := context.Background()

	src := t.TempDir()
	writePrefixedFiles(t, src, "a", 5, 40*1024)
	prefix := fmt.Sprintf("resume-empty-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	require.NoError(t, resume.SaveState(&resume.UploadState{
		UploadID: uploadID, StartTime: time.Now(), SourceDir: src, Bucket: e.bucket, Prefix: prefix,
		Settings: &resume.UploadSettings{},
	}))

	cfg := e.pipelineConfig(e.plain, src, prefix, uploadID, 4)
	cfg.ResumeMode, cfg.ResumeUploadID = true, uploadID
	p, err := NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	require.True(t, e.exists(t, manifest.UploadKey(prefix, uploadID, manifest.ManifestFileNameGZ)))

	_, serr := resume.LoadState(uploadID)
	assert.Error(t, serr, "the completed upload must remove the resume state it was started from")
}
