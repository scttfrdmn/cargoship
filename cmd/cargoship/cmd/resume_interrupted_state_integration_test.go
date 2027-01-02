//go:build integration

package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// holdAfterFirstChunk lets the first chunk object through and holds every
// PUT of another chunk until the request is cancelled. A HEAD or GET of a
// chunk goes through (#1625 review round 3): #1652's judgment of the version
// an upload builds on HEADs that version's chunks.
type holdAfterFirstChunk struct {
	next  http.RoundTripper
	mu    sync.Mutex
	first string
	held  int
}

func (h *holdAfterFirstChunk) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/chunk-") {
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

func (h *holdAfterFirstChunk) heldRequests() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held
}

// TestHoldAfterFirstChunk_HoldsOnlyChunkWrites pins the #1625 review's third
// round, fifth finding: the hold held every request for a chunk after the
// first, HEADs and GETs too. #1652's judgment of the version an upload builds
// on HEADs that version's chunks, so with it every upload interrupted through
// this hold hung. Only a PUT of another chunk is held.
func TestHoldAfterFirstChunk_HoldsOnlyChunkWrites(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	hold := &holdAfterFirstChunk{next: http.DefaultTransport}
	client := &http.Client{Transport: hold}
	do := func(method, path string, wait time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	require.NoError(t, do(http.MethodPut, "/b/p/uploads/u/shard-0/chunk-0.tar.zst", 2*time.Second), "the first chunk goes through")
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		assert.NoError(t, do(method, "/b/p/uploads/parent/shard-1/chunk-1.tar.zst", 2*time.Second), "a %s of a chunk isn't held", method)
	}
	assert.Zero(t, hold.heldRequests())
	assert.Error(t, do(http.MethodPut, "/b/p/uploads/u/shard-1/chunk-1.tar.zst", 100*time.Millisecond), "another chunk's PUT is held")
	assert.Equal(t, 1, hold.heldRequests())
}

// interruptedPipelineUpload runs a chunked upload of src under prefix in
// project and interrupts it once its first chunk is stored, as Ctrl-C does,
// leaving the local resume state the pipeline saves.
func (e *uploadEmulator) interruptedPipelineUpload(t *testing.T, src, prefix, id, project string) {
	t.Helper()
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.ProjectID = project })
}

// asUploadIncremental gives cfg, set up by a test, what `upload
// --incremental` records of a version that builds on another: a set that
// gives a parent alone, and no cycle, is its run without
// --allow-mixed-roots (upload.go). #3170: resume.LoadState refuses a state
// that records a parent and neither, and NewPipeline a config that gives
// neither (#3170 review, round 3).
func asUploadIncremental(cfg *pipeline.PipelineConfig) {
	if cfg.PreviousUploadID != "" && cfg.SyncCycle == "" && cfg.AllowMixedRoots == nil {
		allow := false
		cfg.AllowMixedRoots = &allow
	}
}

// interruptedUploadWith is interruptedPipelineUpload with set applied to the
// run's pipeline config, for an interrupted upload with other settings.
func (e *uploadEmulator) interruptedUploadWith(t *testing.T, src, prefix, id string, set func(*pipeline.PipelineConfig)) {
	t.Helper()
	hold := &holdAfterFirstChunk{next: http.DefaultTransport}
	held := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(substrateURL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.HTTPClient = &http.Client{Transport: hold} })
	cfg := pipeline.DefaultUploadConfig()
	cfg.ScannerWorkers, cfg.ArchiverWorkers, cfg.UploaderWorkers = 1, 2, 2
	cfg.S3Bucket, cfg.S3Prefix, cfg.S3Region, cfg.S3Client = e.bucket, prefix, testRegion, held
	cfg.S3StorageClass = "STANDARD"
	cfg.UploadID, cfg.SourcePath = id, src
	// The commands' own chunking, so the resume finds the stored chunk's files
	// in one of its chunks and skips it.
	cfg.ShardCount = 2
	cfg.EnablePartialManifest = true
	pipeline.RequireChunkedUpload(cfg)
	set(cfg)
	asUploadIncremental(cfg)
	if cfg.SyncCycle != "" && cfg.TrackDeletes == nil {
		// #3170 review, finding 3: and every cycle records whether it
		// tracks deletes (sync.go), which resume.LoadState requires of it.
		cfg.TrackDeletes = new(false)
	}
	p, err := pipeline.NewPipeline(cfg)
	require.NoError(t, err)
	defer func() { _ = p.Close() }() // #3155 review, round 3: the lock of its upload's runs
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = p.Run(ctx, src)
	}()
	require.Eventually(t, func() bool { return hold.heldRequests() > 0 }, 30*time.Second, 10*time.Millisecond,
		"the test needs a second chunk to hold, or the run just finishes")
	require.Eventually(t, func() bool { _, err := resume.LoadState(id); return err == nil }, 30*time.Second, 20*time.Millisecond)
	interrupt()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

func runResumeCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	root := &cobra.Command{Use: "cargoship", SilenceUsage: true}
	root.AddCommand(NewResumeCmd())
	root.SetArgs(append([]string{"resume"}, args...))
	root.SetOut(&out)
	root.SetErr(&out)
	err := root.Execute()
	return out.String(), err
}

// TestResume_InterruptedUploadGatesAndRecordsWhole pins #1438 end to end. The
// state an interrupted upload leaves recorded zero totals, so `cargoship
// resume`'s budget gate (#991) checked 0 bytes and never refused, and the
// cost the resume recorded was the bytes that run sent, without the bytes the
// interrupted run had stored.
func TestResume_InterruptedUploadGatesAndRecordsWhole(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-1438-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261203-%016x", time.Now().UnixNano())
	e.interruptedPipelineUpload(t, src, prefix, id, "resproj")

	runBudgetCmd(t, "set", "resproj", "--volume", tinyGB)
	out, err := runResumeCmd(t, id)
	var quota *cost.VolumeQuotaExceededError
	require.True(t, errors.As(err, &quota), "resume must refuse what is left of the upload over the quota, got %v\n%s", err, out)

	runBudgetCmd(t, "set", "resproj", "--volume", "1")
	out, err = runResumeCmd(t, id)
	require.NoError(t, err, out)
	e.assertRecordedWhole(t, prefix, id, "resproj")
}

// TestResumes_RecordTheWholeUpload pins #1438's cost: `cargoship resume`,
// `upload --resume` and `create upload --resume` each recorded the bytes its
// resumed run sent, without the bytes of the chunk the interrupted run had
// stored, which the resumed run skips. And each records what S3 stores of
// it, that chunk's object too, which its storage is priced on (#1702).
func TestResumes_RecordTheWholeUpload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--project", "resproj")
		}},
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return runCreateUploadDirs(t, e, src, "--prefix", prefix, "--resume", "--upload-id", id, "--project", "resproj")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("resume-1438-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261203-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, "resproj")
			runBudgetCmd(t, "set", "resproj", "--volume", "1")

			out, err := tc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			e.assertRecordedWhole(t, prefix, id, "resproj")
			e.assertRecordedWhereStored(t, prefix)
			e.assertPricedOnWhatS3Stores(t, prefix)
		})
	}
}

// interruptedSource is a source of 3,000 incompressible 4 KiB files. The
// scanner chunks 1,000 files at a time, so it is three chunks, and an
// interrupt after the first leaves two to resume.
func interruptedSource(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	for i := 0; i < interruptedFiles; i++ {
		buf := make([]byte, 4<<10)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		copy(buf, fmt.Sprintf("cargoship-test resume-1438 %04d\n", i))
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%04d.dat", i)), buf, 0o600))
	}
	return src
}

const interruptedFiles = 3000

// assertRecordedWhole checks that the resumed upload id is complete, and that
// project's budget recorded all of it.
func (e *uploadEmulator) assertRecordedWhole(t *testing.T, prefix, id, project string) {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Len(t, m.Files, interruptedFiles)
	assert.InEpsilon(t, float64(m.TotalBytes)/(1<<30), recordedVolumeGB(t, project), 0.001,
		"the resumed upload must be recorded whole: the bytes stored before the interrupt too")
}
