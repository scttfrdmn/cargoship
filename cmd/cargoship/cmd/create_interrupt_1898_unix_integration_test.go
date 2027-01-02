//go:build integration && unix

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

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

// requestProxy is a proxy in front of the emulator that hands each request
// match is true of to handle, with the proxy to forward it with, and
// forwards every other.
func requestProxy(t *testing.T, match func(*http.Request) bool,
	handle func(w http.ResponseWriter, r *http.Request, forward http.Handler)) string {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if match(r) {
			handle(w, r, proxy)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// interruptWhenHeld runs create upload with args, sends SIGINT once held
// receives, then calls release, and returns the run's output and error.
func (e *uploadEmulator) interruptWhenHeld(t *testing.T, held <-chan struct{}, release func(), args ...string) (string, error) {
	t.Helper()
	return interruptRunWhenHeld(t, held, release, func() (string, error) { return e.createUpload(t, args...) })
}

// interruptRunWhenHeld is interruptWhenHeld for any run.
func interruptRunWhenHeld(t *testing.T, held <-chan struct{}, release func(), run func() (string, error)) (string, error) {
	t.Helper()
	// Without this, a SIGINT that nothing else handles ends the test binary.
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGINT)
	defer signal.Stop(keep)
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
	case <-held:
	case r := <-done:
		t.Fatalf("the run ended before its request was held: %v\n%s", r.err, r.out)
	case <-time.After(60 * time.Second):
		t.Fatal("the run's request was never held")
	}
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGINT))
	select {
	case <-keep:
	case <-time.After(10 * time.Second):
		t.Fatal("the SIGINT never arrived")
	}
	// The run's handler got it as keep did; its goroutine records it in
	// microseconds, and this leaves it 200 ms before the request goes on.
	time.Sleep(200 * time.Millisecond)
	release()
	select {
	case r := <-done:
		return r.out, r.err
	case <-time.After(90 * time.Second):
		t.Fatal("the run did not return once it was stopped")
	}
	return "", nil
}

// TestCreateUpload_ASignalAsADirectoryCompletesStopsTheRun pins #1977 review
// round 2 (Low 1). A run of several directories caught signals only while a
// directory's upload ran, and a SIGINT or SIGTERM that landed as one
// completed, while it removed its partial manifest on a context of its own,
// was taken as arriving after the upload: the run went on to upload the
// rest, and exited 0. Under systemd or Kubernetes that lost the stop. One
// handler covers the whole run now, and the run stops before the next
// directory, naming the ones it completed and didn't start.
func TestCreateUpload_ASignalAsADirectoryCompletesStopsTheRun(t *testing.T) {
	e := newUploadEmulator(t)
	a, b := smallTree(t), smallTree(t)
	const prefix = "create-signal-between-1977"
	held, release := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	useEndpoint(t, requestProxy(t, func(r *http.Request) bool {
		return r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/"+manifest.PartialManifestFileNameGZ)
	}, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		first := false
		once.Do(func() { first = true })
		if first { // a's, once its final manifest is stored
			held <- struct{}{}
			select {
			case <-release:
			case <-time.After(20 * time.Second):
			}
		}
		forward.ServeHTTP(w, r)
	}))

	out, err := e.interruptWhenHeld(t, held, func() { close(release) }, a, b, "--prefix", prefix)
	require.Error(t, err, "a SIGINT as a's upload completed stops the run before b's: %s", out)
	assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
	assert.Contains(t, out, "SIGINT arrived after upload ")
	assert.ErrorContains(t, err, "create upload interrupted by SIGINT before the upload of "+b+" started; it stopped no "+
		"upload. Completed: "+a+". Not started (upload without --resume): "+b)
	assert.Len(t, e.manifestsUnder(t, prefix), 1, "only a's upload completed")
}

// TestCreateUpload_ASignalAfterTheManifestIsStoredCompletes pins #1898's
// rule for a signal that lands once the final manifest is stored, as the run
// waits for the response to its write: the upload is complete, so the run
// exits 0 and says the signal came after it (interruptedRun). #1977 review
// round 2 (M1): nothing pinned it; a run that took any signal as an
// interruption passed every test.
func TestCreateUpload_ASignalAfterTheManifestIsStoredCompletes(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	const prefix = "create-signal-stored-1977"
	held := make(chan struct{}, 1)
	var once sync.Once
	useEndpoint(t, requestProxy(t, func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ)
	}, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		rec := httptest.NewRecorder()
		forward.ServeHTTP(rec, r) // S3 stores it
		first := false
		once.Do(func() { first = true })
		if first {
			held <- struct{}{}
			select {
			case <-r.Context().Done(): // the signal ended the write; the run reads the key back
				return
			case <-time.After(20 * time.Second):
			}
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))

	out, err := e.interruptWhenHeld(t, held, func() {}, src, "--prefix", prefix)
	require.NoError(t, err, "the upload completed before the signal: %s", out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	id := ms[0].UploadID
	assert.Contains(t, out, "⚠️  SIGINT arrived after upload "+id+" completed; the upload is complete")
	// #1977 review round 3: once, not again after the loop.
	assert.Equal(t, 1, strings.Count(out, "arrived after upload"), "once")
	_, err = resume.LoadState(id)
	assert.Error(t, err, "the completed upload's resume state is removed")
}

// TestCreateUpload_StoppedBeforeItRecordsAChunkResumes pins #1977 review
// round 2 (Low 2). A run stopped before it recorded its first chunk saves its
// local resume state, and no partial manifest, and says to run the same
// command with --resume. `create upload --resume` auto-detected an upload by
// its partial manifest alone, so it found none: "no interrupted upload of
// SRC found". It looks for the local state too now, as upload --resume does.
func TestCreateUpload_StoppedBeforeItRecordsAChunkResumes(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "create-signal-first-chunk-1977"
	held, release := make(chan struct{}, 1), make(chan struct{})
	useEndpoint(t, chunkProxy(t, func(w http.ResponseWriter, r *http.Request) bool {
		_, _ = io.Copy(io.Discard, r.Body) // the server sees the client go only once the body is read
		select {
		case held <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done(): // the run gave up on it
		case <-release: // refused, so no chunk is stored
			http.Error(w, "cargoship-test 1977: every chunk write is refused", http.StatusForbidden)
		case <-time.After(20 * time.Second):
			http.Error(w, "cargoship-test 1977: every chunk write is refused", http.StatusForbidden)
		}
		return true
	}))

	out, err := e.interruptWhenHeld(t, held, func() { close(release) }, src, "--prefix", prefix)
	require.Error(t, err, out)
	assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "run the same command with --resume to continue it")
	var stopped *InterruptedError
	require.True(t, errors.As(err, &stopped), "%v", err)
	id := stopped.UploadID
	require.NotEmpty(t, id)
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
	_, perr := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.True(t, manifest.IsNotFound(perr), "the run stored no partial manifest: %v", perr)
	_, lerr := resume.LoadState(id)
	require.NoError(t, lerr, "the run saved its local resume state")

	useEndpoint(t, substrateURL)
	out, err = e.createUpload(t, src, "--prefix", prefix, "--resume")
	require.NoError(t, err, "the --resume its error gave completes the upload: %s", out)
	assert.Contains(t, out, fmt.Sprintf("Detected upload ID: %s", id))
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err, "upload %s is complete: %s", id, out)
	assert.Len(t, m.Files, interruptedFiles)
}

// TestCreateUpload_ASignalBeforeAResumedRunStartsKeepsTheResume pins #1977
// review round 3 (F1). A signal caught before a directory's run starts stops
// the run there; for a `--resume` run, as its pipeline read the partial
// manifest again (pipeline.NewPipeline), it said to upload the directory
// without --resume, which starts another upload and leaves the resumed one's
// stored chunks behind, and named no upload. It says to run the command again
// with --resume, names the upload, and that resume completes it.
func TestCreateUpload_ASignalBeforeAResumedRunStartsKeepsTheResume(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "create-signal-resume-start-1977"
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
	held, release := make(chan struct{}, 1), make(chan struct{})
	var mu sync.Mutex
	reads := 0
	useEndpoint(t, requestProxy(t, func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+manifest.PartialManifestFileNameGZ)
	}, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		mu.Lock()
		reads++
		n := reads
		mu.Unlock()
		if n == 2 { // NewPipeline's; the first is the resume's own (findCreateResume)
			held <- struct{}{}
			select {
			case <-release:
			case <-time.After(20 * time.Second):
			}
		}
		forward.ServeHTTP(w, r)
	}))

	out, err := e.interruptWhenHeld(t, held, func() { close(release) }, src, "--prefix", prefix, "--resume", "--upload-id", id)
	require.Error(t, err, out)
	assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "upload "+id+" interrupted by SIGINT: the chunks stored so far and the resume state are "+
		"kept; run the same command with --resume to continue it")
	assert.NotContains(t, err.Error(), "without --resume")
	var stopped *InterruptedError
	require.True(t, errors.As(err, &stopped), "%v", err)
	assert.Equal(t, id, stopped.UploadID, "a --json error names the upload")
	_, lerr := resume.LoadState(id)
	require.NoError(t, lerr, "the upload's resume state is kept")

	useEndpoint(t, substrateURL)
	out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
	require.NoError(t, err, "the --resume it names completes the upload: %s", out)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	assert.Len(t, m.Files, interruptedFiles)
}

// heldLine is a command's stdout that holds the write of a line holding
// marker until release closes, and closes held as it does.
type heldLine struct {
	lockedBuffer
	marker  string
	held    chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *heldLine) Write(p []byte) (int, error) {
	if strings.Contains(string(p), h.marker) {
		h.once.Do(func() {
			close(h.held)
			<-h.release
		})
	}
	return h.lockedBuffer.Write(p)
}

// TestCreateUpload_ASignalAfterTheLastDirectoryIsWarnedOf pins #1977 review
// round 3's low: a signal after the last directory's run, as the run
// recorded its cost and printed its result, came after every check, and was
// taken in silence: exit 0, and not a word. The upload stands, so it still
// exits 0, and says the signal came after it. Here it lands as the run writes
// the directory's --progress-format json line, its last step.
func TestCreateUpload_ASignalAfterTheLastDirectoryIsWarnedOf(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	const prefix = "create-signal-last-1977"
	stdout := &heldLine{marker: `"status":"success"`, held: make(chan struct{}), release: make(chan struct{})}
	var stderr lockedBuffer
	out, err := interruptRunWhenHeld(t, stdout.held, func() { close(stdout.release) }, func() (string, error) {
		c := NewCreatePipelineCmd()
		c.SetArgs([]string{src, "--prefix", prefix, "--bucket", e.bucket, "--region", testRegion,
			"--progress-format", "json", "--workers", "2"})
		c.SetOut(stdout)
		c.SetErr(&stderr)
		c.SilenceUsage = true
		err := c.Execute()
		return stderr.String(), err
	})
	require.NoError(t, err, "the upload completed before the signal: %s", out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	assert.Contains(t, out, "⚠️  SIGINT arrived after upload "+ms[0].UploadID+" completed; the upload is complete")
	assert.Equal(t, 1, strings.Count(out, "arrived after upload"), "once")
	assert.Contains(t, stdout.String(), `"upload_id":"`+ms[0].UploadID+`"`)
}
