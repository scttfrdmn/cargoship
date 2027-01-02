//go:build integration && unix

package cmd

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUpload_AStopEndsItsInFlightChunkWrite pins #1983 for `cargoship
// upload`: a chunk write in flight when the upload is stopped (SIGTERM, as
// Ctrl-C) ends with the run, and the chunk's multipart upload is aborted. The
// proxy reads the held write's body before it waits: Go's HTTP/1.1 server
// sees a client go only once the handler has read the body, so a handler
// that holds a write unread never sees it end. #1983's probe held one that
// way, which made the write look as if it outlived the run.
func TestUpload_AStopEndsItsInFlightChunkWrite(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "stop-inflight-1983"
	stopWithAChunkWriteInFlight(t, e, prefix, func(src string) (string, error) {
		return e.upload(t, src, prefix, "--direct-upload=false")
	})
}

// TestCreateUpload_AStopEndsItsInFlightChunkWrite is #1983's pin for
// `cargoship create upload`, which stops on a signal since #1898 and uploads
// its chunks through the transfer manager, not a transporter.
func TestCreateUpload_AStopEndsItsInFlightChunkWrite(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "create-stop-inflight-1983"
	stopWithAChunkWriteInFlight(t, e, prefix, func(src string) (string, error) {
		return e.createUpload(t, src, "--prefix", prefix)
	})
}

// stopWithAChunkWriteInFlight runs run on a source of one chunk that goes up
// as a multipart upload, holds its chunk write, stops the run with SIGTERM,
// and requires the held write to end with the run, the run to say it was
// interrupted, and no multipart upload of it to be left open under prefix.
func stopWithAChunkWriteInFlight(t *testing.T, e *uploadEmulator, prefix string, run func(src string) (string, error)) {
	t.Helper()
	// One file of 72 MiB of incompressible data: one chunk, over the 64 MiB
	// part size, so it goes up as a multipart upload.
	src := t.TempDir()
	buf := make([]byte, 72<<20)
	_, err := rand.Read(buf)
	require.NoError(t, err)
	copy(buf, "cargoship-test 1983\n")
	require.NoError(t, os.WriteFile(filepath.Join(src, "big.dat"), buf, 0o600))

	var created, held atomic.Int32
	var ended atomic.Int64
	heldOnce := make(chan struct{}, 1)
	useEndpoint(t, chunkProxy(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			if r.URL.Query().Has("uploads") {
				created.Add(1)
			}
			return false
		}
		// Read first: the server sees the client go only once the body is read.
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return true // the client went while it was sending
		}
		held.Add(1)
		select {
		case heldOnce <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			ended.CompareAndSwap(0, time.Now().UnixNano())
		case <-time.After(20 * time.Second):
			http.Error(w, "cargoship-test 1983: the held chunk write outlived the run", http.StatusServiceUnavailable)
		}
		return true
	}))

	type ran struct {
		out string
		err error
	}
	done := make(chan ran, 1)
	go func() {
		out, err := run(src)
		done <- ran{out, err}
	}()
	select {
	case <-heldOnce:
	case r := <-done:
		t.Fatalf("the run ended before a chunk write was held: %v\n%s", r.err, r.out)
	case <-time.After(60 * time.Second):
		t.Fatal("no chunk write was held")
	}

	// Without this, a SIGTERM the run's handler doesn't take ends the test binary.
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)
	stopped := time.Now()
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	require.Eventually(t, func() bool { return ended.Load() != 0 }, 5*time.Second, 10*time.Millisecond,
		"the held chunk write didn't end with the run")
	t.Logf("the held write ended %v after the stop", time.Unix(0, ended.Load()).Sub(stopped))

	var r ran
	select {
	case r = <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the run did not return after SIGTERM")
	}
	var interrupted *InterruptedError
	require.True(t, errors.As(r.err, &interrupted), "want an interrupted upload: %v\n%s", r.err, r.out)
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(interrupted.UploadID, io.Discard) })
	require.Positive(t, created.Load(), "the chunk must have gone up as a multipart upload")

	// The emulator ignores Prefix on ListMultipartUploads (#1742), so only
	// this upload's are counted.
	out, err := e.s3.ListMultipartUploads(context.Background(), &s3.ListMultipartUploadsInput{Bucket: aws.String(e.bucket)})
	require.NoError(t, err)
	var open []string
	for _, u := range out.Uploads {
		if strings.HasPrefix(aws.ToString(u.Key), prefix+"/") {
			open = append(open, aws.ToString(u.Key))
		}
	}
	assert.Empty(t, open, "a stopped run aborts the multipart uploads it had in flight")
}
