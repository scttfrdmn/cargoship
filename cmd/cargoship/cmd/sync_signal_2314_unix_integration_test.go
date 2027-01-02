//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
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

// stateUnder returns the upload ID of the local resume state saved for
// bucket and prefix, or "" when there is none.
func stateUnder(bucket, prefix string) string {
	states, _, err := resume.ListStates()
	if err != nil {
		return ""
	}
	for _, s := range states {
		if s.Bucket == bucket && s.Prefix == prefix {
			return s.UploadID
		}
	}
	return ""
}

// #2314 review: these runs' chunks are far below the 64 MiB part size, so
// they open no multipart upload, and an assertion that none is left open
// can't fail. That an interrupt aborts the ones it finds open is pinned in
// pkg/pipeline (TestUpload_InterruptAbortsOpenMultipartUploads, #1437), on
// the cancel these commands' handlers make.

// signalledRun is a sync that a signal reached mid-run.
type signalledRun struct {
	id    string // its upload ID
	first string // the request path of the one chunk it stored
	out   string
	err   error
}

// signalledSync runs `cargoship sync SRC s3://bucket/prefix ARGS...` through
// an endpoint that holds every chunk write after the first, and sends sig to
// the process once the sync stored its first chunk and saved its resume
// state under stored, the prefix it stores under. A sync the signal doesn't
// stop is let finish, and fails the test.
func (e *uploadEmulator) signalledSync(t *testing.T, src, prefix, stored string, sig syscall.Signal,
	args ...string) signalledRun {
	t.Helper()
	endpoint, hold, release := holdingEndpointVia(t, http.DefaultTransport)
	useEndpoint(t, endpoint)
	// Without this, a signal nothing else handles ends the test binary.
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, sig)
	defer signal.Stop(keep)

	done := make(chan signalledRun, 1)
	go func() {
		var buf bytes.Buffer
		c := NewSyncCmd()
		c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, args...))
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SilenceUsage = true
		err := c.Execute()
		done <- signalledRun{out: buf.String(), err: err}
	}()
	var id string
	require.Eventually(t, func() bool { id = stateUnder(e.bucket, stored); return hold.heldRequests() > 0 && id != "" },
		60*time.Second, 20*time.Millisecond, "the sync must store its first chunk, and save its state, with a second chunk to hold")
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	require.NoError(t, syscall.Kill(syscall.Getpid(), sig))
	var r signalledRun
	select {
	case r = <-done:
	case <-time.After(30 * time.Second):
		release()
		r = <-done
		t.Fatalf("the sync didn't stop on %v, and ran on to %v\n%s", sig, r.err, r.out)
	}
	release()
	hold.mu.Lock()
	r.id, r.first = id, hold.first
	hold.mu.Unlock()
	return r
}

// TestSync_StopsOnASignal pins #2314: `cargoship sync`, the command cron and
// systemd run, installed no SIGINT or SIGTERM handler, so a timeout or a
// shutdown killed it mid-run. It saved no checkpoint and said nothing, and
// `cargoship resume` then found no saved progress and uploaded everything
// again. It stops as upload does now: it keeps what it stored, saves its
// partial manifest and its resume state, exits 130 or 143, and names
// `cargoship resume`, which continues it without storing the stored chunk
// again.
func TestSync_StopsOnASignal(t *testing.T) {
	for _, tc := range []struct {
		sig  syscall.Signal
		name string
		code int
	}{
		{syscall.SIGTERM, "SIGTERM", ExitTerminated},
		{syscall.SIGINT, "SIGINT", ExitInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := "sync-signal-2314-" + tc.name

			r := e.signalledSync(t, src, prefix, prefix, tc.sig)
			require.Error(t, r.err, "a sync stopped by %s must say so: %s", tc.name, r.out)
			assert.Equal(t, tc.code, ExitCode(r.err), "%v", r.err)
			var stopped *InterruptedError
			require.True(t, errors.As(r.err, &stopped), "%v", r.err)
			assert.Equal(t, r.id, stopped.UploadID)
			assert.ErrorContains(t, r.err, "sync upload "+r.id+" interrupted by "+tc.name)
			assert.ErrorContains(t, r.err, "run `cargoship resume "+r.id+"` to continue it")
			assert.NotContains(t, r.err.Error(), "--resume", "sync has no --resume flag")

			assert.True(t, resume.StateExists(r.id), "the resume state is kept: %v", r.err)
			partial, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, r.id)
			require.NoError(t, err, "the partial manifest is saved")
			require.NotEmpty(t, partial.Chunks, "the partial manifest records the chunk stored before the signal")
			assert.Empty(t, syncUploadIDs(t, e, prefix), "no version is recorded")

			// The resume continues from the stored chunk.
			var mu sync.Mutex
			var written []string
			useEndpoint(t, chunkProxy(t, func(_ http.ResponseWriter, req *http.Request) bool {
				if req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/chunk-") {
					mu.Lock()
					written = append(written, req.URL.Path)
					mu.Unlock()
				}
				return false
			}))
			out, err := runResumeCmd(t, r.id)
			require.NoError(t, err, out)
			assert.Equal(t, []string{r.id}, syncUploadIDs(t, e, prefix), "the resume records the sync's version")
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, r.id)
			require.NoError(t, err)
			assert.Len(t, m.Files, interruptedFiles)
			mu.Lock()
			defer mu.Unlock()
			assert.NotEmpty(t, written, "the resume stores the chunks the stopped sync didn't")
			assert.NotContains(t, written, r.first, "the resume skips the chunk the stopped sync stored")
			assert.False(t, resume.StateExists(r.id), "the completed upload's resume state is removed")
		})
	}
}

// TestSync_StopsOnASignal_WriterID pins #2314 for a `cargoship sync
// --writer-id`, the fleet's layout, which an operator runs in a ghostship
// agent's container with the writer's role: it saves no partial manifest,
// since that role can't delete one once the version is recorded, and its
// error says so, and that the resume uploads its changes again.
func TestSync_StopsOnASignal_WriterID(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "sync-signal-writer-2314"
	stored := prefix + "/writers/w1"

	r := e.signalledSync(t, src, prefix, stored, syscall.SIGTERM, "--writer-id", "w1")
	require.Error(t, r.err, r.out)
	assert.Equal(t, ExitTerminated, ExitCode(r.err), "%v", r.err)
	assert.ErrorContains(t, r.err, "sync upload "+r.id+" interrupted by SIGTERM")
	assert.ErrorContains(t, r.err, "a sync with --writer-id saves no partial manifest")
	assert.ErrorContains(t, r.err, "run `cargoship resume "+r.id+"` to finish it, uploading its changes again")
	assert.True(t, resume.StateExists(r.id), "the resume state is kept: %v", r.err)
	_, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, stored, r.id)
	assert.True(t, manifest.IsNotFound(err), "no partial manifest is saved: %v", err)
}

// TestGhostshipCycle_StopsOnASignal pins #2314 for a `ghostship run` cycle,
// whose context the agent's signal.NotifyContext cancels on SIGINT or
// SIGTERM. The cycle kept what it stored and its resume state, as sync does
// now, but its failure was "sync completed with N error(s): upload
// interrupted: context canceled", and the pipeline's line said to "run the
// same command with --resume", which ghostship run doesn't take. Its failure
// says what the agent does with the upload now.
func TestGhostshipCycle_StopsOnASignal(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	endpoint, hold, release := holdingEndpointVia(t, http.DefaultTransport)
	p := fleetCycleParams(t, e, src, s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) }))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()

	done := make(chan error, 1)
	go func() {
		_, err := runOneSync(ctx, p)
		done <- err
	}()
	var id string
	require.Eventually(t, func() bool { id = stateUnder(e.bucket, p.prefix); return hold.heldRequests() > 0 && id != "" },
		60*time.Second, 20*time.Millisecond, "the cycle must store its first chunk, and save its state, with a second chunk to hold")
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		release()
		err = <-done
		t.Fatalf("the cycle didn't stop on SIGTERM, and ran on to %v", err)
	}
	release()

	var stopped *cycleInterruptedError
	require.True(t, errors.As(err, &stopped), "%v", err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "cycle upload "+id+" interrupted (terminated signal received)")
	assert.ErrorContains(t, err, "its next cycle backs up the changes again as a new upload")
	assert.NotContains(t, err.Error(), "--resume", "ghostship run has no --resume flag")
	assert.True(t, resume.StateExists(id), "the cycle's resume state is kept: %v", err)
}

// heldUploadIDCheck returns an endpoint that holds the pipeline's check
// that a fresh upload's ID is unused under prefix (manifest.RefuseUsedUploadID,
// a listing of uploads/<id>/ before the first write) until the client gives
// up on it, and a channel that receives once it is held.
func heldUploadIDCheck(t *testing.T, prefix string) (endpoint string, held <-chan struct{}) {
	t.Helper()
	ch := make(chan struct{}, 1)
	endpoint = requestProxy(t, func(r *http.Request) bool {
		q := r.URL.Query()
		p := q.Get("prefix")
		return r.Method == http.MethodGet && q.Get("list-type") == "2" && q.Get("max-keys") == "1" &&
			strings.HasPrefix(p, prefix+"/uploads/") && strings.HasSuffix(p, "/") &&
			!strings.Contains(strings.TrimSuffix(strings.TrimPrefix(p, prefix+"/uploads/"), "/"), "/")
	}, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		select {
		case ch <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done(): // the run gave up on it
		case <-time.After(20 * time.Second): // nothing gave up on it
			forward.ServeHTTP(w, r)
		}
	})
	return endpoint, ch
}

// TestSync_ASignalBeforeItsFirstWrite_2314 pins the #2314 review's item 1: a
// signal that lands before the sync's first write, as the pipeline checks
// that its upload ID is unused, was reported as resumable: "run `cargoship
// resume <id>` to continue it". No state was saved, so that resume failed
// with "failed to load upload state". The sync says nothing is kept, and
// that running it again is all it takes.
func TestSync_ASignalBeforeItsFirstWrite_2314(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2314 a\n", "b.txt": "cargoship-test 2314 b\n"})
	const prefix = "sync-signal-first-write-2314"
	endpoint, held := heldUploadIDCheck(t, prefix)
	useEndpoint(t, endpoint)
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)

	done := make(chan signalledRun, 1)
	go func() {
		var buf bytes.Buffer
		c := NewSyncCmd()
		c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"})
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SilenceUsage = true
		err := c.Execute()
		done <- signalledRun{out: buf.String(), err: err}
	}()
	select {
	case <-held:
	case <-time.After(60 * time.Second):
		t.Fatal("the sync never checked its upload ID")
	}
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	var r signalledRun
	select {
	case r = <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the sync did not return after SIGTERM")
	}

	require.Error(t, r.err, r.out)
	assert.Equal(t, ExitTerminated, ExitCode(r.err), "%v", r.err)
	var stopped *InterruptedError
	require.True(t, errors.As(r.err, &stopped), "%v", r.err)
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(stopped.UploadID, io.Discard) })
	assert.ErrorContains(t, r.err, "sync upload "+stopped.UploadID+" interrupted by SIGTERM before it stored anything: "+
		"nothing is kept and no resume state was saved, so running the sync again is all it takes")
	assert.NotContains(t, r.err.Error(), "cargoship resume", "there is nothing to resume")
	assert.False(t, resume.StateExists(stopped.UploadID), "no resume state is saved")
	useEndpoint(t, substrateURL)
	assert.Empty(t, e.keys(t, prefix), "nothing is stored")
}
