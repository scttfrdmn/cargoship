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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// slowPartialSaves is a transport in front of the emulator for the #1779
// review's second round. It holds every direct file's PUT after the first
// until the first PUT of the partial manifest arrives, so the save the first
// stored file starts is sent before the run can end. It delays each PUT of
// the partial manifest by delay, or, with holdFirst, holds the first one until
// the client gives up on it, then sends a PUT still wanted (stored) and counts
// one given up on (abandoned).
type slowPartialSaves struct {
	next      http.RoundTripper
	delay     time.Duration
	holdFirst bool

	mu        sync.Mutex
	files     int
	saves     int
	sent      chan struct{} // closed once the first save's PUT arrives
	stored    atomic.Int32
	abandoned atomic.Int32
}

func newSlowPartialSaves(next http.RoundTripper, delay time.Duration, holdFirst bool) *slowPartialSaves {
	return &slowPartialSaves{next: next, delay: delay, holdFirst: holdFirst, sent: make(chan struct{})}
}

func (s *slowPartialSaves) RoundTrip(r *http.Request) (*http.Response, error) {
	switch {
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/"+DirectFilesSegment+"/"):
		s.mu.Lock()
		s.files++
		wait := s.files > 1
		s.mu.Unlock()
		if wait {
			select {
			case <-s.sent:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return s.next.RoundTrip(r)
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+manifest.PartialManifestFileNameGZ):
	default:
		return s.next.RoundTrip(r)
	}
	s.mu.Lock()
	s.saves++
	first := s.saves == 1
	s.mu.Unlock()
	if first {
		close(s.sent)
	}
	wait := time.After(s.delay)
	if first && s.holdFirst {
		wait = nil // until the client gives up
	}
	select {
	case <-wait:
	case <-r.Context().Done():
		s.abandoned.Add(1)
		return nil, r.Context().Err()
	}
	resp, err := s.next.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusOK {
		s.stored.Add(1)
	}
	return resp, err
}

// periodicSavePipeline is a direct upload of files files under a new prefix,
// through rt, with its saves bounded by bound once the run is cancelled.
func periodicSavePipeline(t *testing.T, f *modeFixture, rt http.RoundTripper, files int, bound time.Duration) (*Pipeline, string) {
	t.Helper()
	src := t.TempDir()
	writePrefixedFiles(t, src, "r", files, 4*1024)
	prefix := fmt.Sprintf("periodic-save-1779r2-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.DeleteState(uploadID) })
	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3Client: f.client(rt), S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, DirectUploadWorkers: 2,
		ForceDirectUpload: true, EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	})
	require.NoError(t, err)
	p.saveBound = bound
	return p, src
}

// TestPeriodicSave_ASaveSlowerThanTheBoundIsStored pins the #1779 review's
// second round: the bound an interrupt puts on a save in flight applied to
// every periodic save, interrupt or not. Before #1779 a periodic save ran on
// the run's context, which has no deadline. A large partial manifest on a
// slow link took longer than the bound, so every save failed, and an
// interrupted upload had no resume point in S3. A save now has no deadline
// while the run is live.
func TestPeriodicSave_ASaveSlowerThanTheBoundIsStored(t *testing.T) {
	const bound = 50 * time.Millisecond
	f := newModeFixture(t)
	slow := newSlowPartialSaves(http.DefaultTransport, 8*bound, false)
	p, src := periodicSavePipeline(t, f, slow, 4, bound)

	result, err := p.Run(context.Background(), src)
	require.NoError(t, err)
	require.True(t, result.Success, "%v", result.Errors)
	assert.Zero(t, slow.abandoned.Load(), "no save is abandoned while the run is live")
	assert.Positive(t, slow.stored.Load(), "the periodic save, slower than the bound, is stored")
}

// TestInterrupt_ASaveAbandonedAtTheBoundIsWarned pins the round's first nit.
// A save in flight at an interrupt that is still sending once the bound is
// up is abandoned, and S3 may store it after the interrupt's own save: the
// partial manifest then records fewer files than were stored, and a resume
// uploads those again. That costs no data, but it was silent. The run says
// so, and returns within the two bounds: the save in flight's, then its own.
func TestInterrupt_ASaveAbandonedAtTheBoundIsWarned(t *testing.T) {
	const bound = 100 * time.Millisecond
	f := newModeFixture(t)
	slow := newSlowPartialSaves(http.DefaultTransport, 0, true)
	p, src := periodicSavePipeline(t, f, slow, 4, bound)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var took time.Duration
	// #2420: the warning is on stderr.
	out := captureStderr(t, func() {
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			_, _ = p.Run(ctx, src)
		}()
		select {
		case <-slow.sent:
		case <-time.After(30 * time.Second):
			t.Error("the first save of the partial manifest was never sent")
			return
		}
		// While the run is live the save is held without a deadline.
		time.Sleep(4 * bound)
		assert.Zero(t, slow.abandoned.Load(), "a save isn't abandoned while the run is live")
		start := time.Now()
		cancel()
		select {
		case <-finished:
			took = time.Since(start)
		case <-time.After(30 * time.Second):
			t.Error("Run did not return after its context was cancelled")
		}
	})
	assert.Equal(t, int32(1), slow.abandoned.Load(), "the save held past the bound is abandoned")
	assert.Contains(t, out, "abandoned", "the run says the save was abandoned:\n%s", out)
	assert.Contains(t, out, "a resume may upload", "and what that costs:\n%s", out)
	assert.Less(t, took, 2*bound+5*time.Second, "the run waits for the save in flight, then its own, each bounded")
}

// stdoutOf returns what fn writes to os.Stdout. The pipeline's warnings are
// on stderr (#2420).
func stdoutOf(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	saved := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stdout = saved }()
	fn()
	os.Stdout = saved
	_ = w.Close()
	return <-done
}
