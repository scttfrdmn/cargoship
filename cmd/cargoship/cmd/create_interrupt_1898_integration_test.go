//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// chunkWriteKey matches a chunk write's path: its upload ID, and its key
// under the prefix.
var chunkWriteKey = regexp.MustCompile(`/(uploads/([^/]+)/shard-\d+/chunk-[^/?]+)`)

// heldChunks is an endpoint that lets each upload's first chunk write through
// and holds its others until the run gives up on them, so a run can be
// stopped with a chunk stored and others in flight.
type heldChunks struct {
	url   string
	held  chan struct{} // receives once a write is held
	mu    sync.Mutex
	first map[string]string // upload ID → the key, under the prefix, of its first chunk
	id    string            // the upload whose write was held first
}

func holdChunks(t *testing.T) *heldChunks {
	t.Helper()
	h := &heldChunks{held: make(chan struct{}, 1), first: map[string]string{}}
	h.url = chunkProxy(t, func(w http.ResponseWriter, r *http.Request) bool {
		m := chunkWriteKey.FindStringSubmatch(r.URL.Path)
		if m == nil {
			return false
		}
		h.mu.Lock()
		first, ok := h.first[m[2]]
		if !ok {
			first = m[1]
			h.first[m[2]] = first
		}
		if m[1] != first && h.id == "" {
			h.id = m[2]
		}
		h.mu.Unlock()
		if m[1] == first {
			return false
		}
		// Read first: the server sees the client go only once the body is read.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "cargoship-test 1898: the chunk body could not be read", http.StatusInternalServerError) // not an empty 200
			return true
		}
		select {
		case h.held <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done(): // the run gave up on it
			return true
		case <-time.After(20 * time.Second): // nothing gave up on it: let it through
			r.Body = io.NopCloser(bytes.NewReader(body))
			return false
		}
	})
	return h
}

// stopped is a create upload run that was stopped mid-run.
type stopped struct {
	out   string
	err   error
	id    string // the upload it stopped
	first string // the key, under the prefix, of that upload's one stored chunk
}

// stopCreate runs run, and once it holds a chunk write of an upload that has
// recorded its first chunk, calls stop. It returns the run's result and the
// upload it stopped. The chunk's object alone is no sign: the run records it
// once the write returns, and a stop before then leaves it unrecorded.
func (e *uploadEmulator) stopCreate(t *testing.T, h *heldChunks, prefix string, run func() (string, error), stop func()) stopped {
	t.Helper()
	type ran struct {
		out string
		err error
	}
	done := make(chan ran, 1)
	go func() {
		out, err := run()
		done <- ran{out, err}
	}()
	select {
	case <-h.held:
	case r := <-done:
		t.Fatalf("the run ended before it wrote a second chunk: %v\n%s", r.err, r.out)
	case <-time.After(60 * time.Second):
		t.Fatal("the run never wrote a second chunk")
	}
	h.mu.Lock()
	s := stopped{id: h.id, first: h.first[h.id]}
	h.mu.Unlock()
	require.NotEmpty(t, s.id)
	t.Cleanup(func() { _ = resume.DeleteState(s.id) })
	// The run saves its partial manifest once it has recorded a chunk (#1244).
	e.waitStored(t, manifest.UploadKey(prefix, s.id, manifest.PartialManifestFileNameGZ))

	stop()
	select {
	case r := <-done:
		s.out, s.err = r.out, r.err
	case <-time.After(90 * time.Second):
		t.Fatal("the run did not return once it was stopped")
	}
	return s
}

// waitStored waits for key to be stored.
func (e *uploadEmulator) waitStored(t *testing.T, key string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was never stored: %v", key, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// interruptCreate runs create upload with args, and stops it with SIGINT.
func (e *uploadEmulator) interruptCreate(t *testing.T, h *heldChunks, prefix string, args ...string) stopped {
	t.Helper()
	// Without this, a SIGINT that nothing else handles ends the test binary.
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGINT)
	defer signal.Stop(keep)
	return e.stopCreate(t, h, prefix, func() (string, error) { return e.createUpload(t, args...) }, func() {
		require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGINT))
	})
}

// createUploadContext is createUpload, run with ctx as the command's context.
func (e *uploadEmulator) createUploadContext(ctx context.Context, t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewCreatePipelineCmd()
	c.SetArgs(append(args, "--bucket", e.bucket, "--region", testRegion, "--quiet", "--progress-format", "text", "--workers", "2"))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.ExecuteContext(ctx)
	return out.String(), err
}

// assertResumable checks what a stopped run keeps: its resume state, and a
// partial manifest that records the chunk it stored.
func (e *uploadEmulator) assertResumable(t *testing.T, prefix string, s stopped) {
	t.Helper()
	_, err := resume.LoadState(s.id)
	require.NoError(t, err, "the resume state is saved: %s", s.out)
	partial, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, s.id)
	require.NoError(t, err, "the partial manifest is saved: %s", s.out)
	var keys []string
	for _, c := range partial.Chunks {
		keys = append(keys, c.S3Key)
	}
	assert.Contains(t, keys, s.first, "the partial manifest records the chunk stored before the stop")
}

// resumeCreate runs `create upload --resume` with args, and checks that it
// completes the upload s stopped without writing its stored chunk again.
func (e *uploadEmulator) resumeCreate(t *testing.T, prefix string, s stopped, args ...string) {
	t.Helper()
	var mu sync.Mutex
	var written []string
	useEndpoint(t, chunkProxy(t, func(_ http.ResponseWriter, r *http.Request) bool {
		if m := chunkWriteKey.FindStringSubmatch(r.URL.Path); m != nil {
			mu.Lock()
			written = append(written, m[1])
			mu.Unlock()
		}
		return false
	}))
	out, err := e.createUpload(t, append(args, "--resume")...)
	require.NoError(t, err, "create upload --resume completes the stopped upload: %s", out)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, s.id)
	require.NoError(t, err, "the stopped upload is complete: %s", out)
	assert.Len(t, m.Files, interruptedFiles)
	mu.Lock()
	defer mu.Unlock()
	assert.NotEmpty(t, written, "the resume stores the chunks the stopped run didn't")
	assert.NotContains(t, written, s.first, "the resume skips the chunk the stopped run stored")
	_, err = resume.LoadState(s.id)
	assert.Error(t, err, "the completed upload's resume state is removed")
}

// TestCreateUpload_StopsOnASignal pins #1898: create upload ran on
// context.Background() with no signal handling, so Ctrl-C killed it mid-run,
// without the checkpoint upload saves when it is stopped (#1244). It now
// stops as upload does: what it stored, the partial manifest and the resume
// state are kept, it exits 130 for SIGINT, and `create upload --resume`
// completes the upload.
func TestCreateUpload_StopsOnASignal(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "create-signal-1898"
	args := []string{src, "--prefix", prefix}
	h := holdChunks(t)
	useEndpoint(t, h.url)

	s := e.interruptCreate(t, h, prefix, args...)
	require.Error(t, s.err, "a run stopped by SIGINT must say so: %s", s.out)
	assert.Equal(t, ExitInterrupted, ExitCode(s.err), "%v", s.err)
	assert.ErrorContains(t, s.err, "upload "+s.id+" interrupted by SIGINT")
	assert.ErrorContains(t, s.err, "run the same command with --resume to continue it")
	e.assertResumable(t, prefix, s)

	e.resumeCreate(t, prefix, s, args...)
}

// TestCreateUpload_StopsWhenItsContextIsCancelled pins #1898's other half:
// the run stops when the command's context is cancelled, and keeps what a
// resume continues from. It ignored that context for its own.
func TestCreateUpload_StopsWhenItsContextIsCancelled(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "create-cancel-1898"
	args := []string{src, "--prefix", prefix}
	h := holdChunks(t)
	useEndpoint(t, h.url)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := e.stopCreate(t, h, prefix, func() (string, error) { return e.createUploadContext(ctx, t, args...) }, cancel)
	require.Error(t, s.err, "a run whose context was cancelled did not complete: %s", s.out)
	e.assertResumable(t, prefix, s)

	e.resumeCreate(t, prefix, s, args...)
}

// TestCreateUpload_StopsOnASignal_SeveralDirectories pins #1898 for a run of
// several directories, each its own upload. --resume takes one SOURCE_DIR,
// so "run the same command with --resume" would be refused: the error names
// the directory to resume alone, and the ones the run completed and didn't
// start.
func TestCreateUpload_StopsOnASignal_SeveralDirectories(t *testing.T) {
	e := newUploadEmulator(t)
	before, src, after := smallTree(t), interruptedSource(t), smallTree(t)
	const prefix = "create-signal-dirs-1898"
	h := holdChunks(t)
	useEndpoint(t, h.url)

	s := e.interruptCreate(t, h, prefix, before, src, after, "--prefix", prefix)
	require.Error(t, s.err, "a run stopped by SIGINT must say so: %s", s.out)
	assert.Equal(t, ExitInterrupted, ExitCode(s.err), "%v", s.err)
	assert.ErrorContains(t, s.err, "upload "+s.id+" of "+src+" interrupted by SIGINT")
	assert.ErrorContains(t, s.err, fmt.Sprintf("run the same command with --resume and %s as its only SOURCE_DIR to continue it", src))
	assert.ErrorContains(t, s.err, "Completed: "+before+".")
	assert.ErrorContains(t, s.err, "Not started (upload without --resume): "+after)
	assert.NotContains(t, s.err.Error(), "run the same command with --resume to continue it")
	e.assertResumable(t, prefix, s)
	var sources []string
	for _, m := range e.manifestsUnder(t, prefix) {
		sources = append(sources, m.SourcePath)
	}
	assert.Len(t, sources, 1, "only the first directory's upload completed")

	e.resumeCreate(t, prefix, s, src, "--prefix", prefix)
}
