//go:build integration

package pipeline

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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

// slowFirstPartialSave is a transport in front of the emulator for #1779. It
// lets one direct file's PUT through, holds the rest until the first PUT of
// the partial manifest arrives, so that save's snapshot records exactly one
// file, and holds that PUT, a slow request, until release is closed.
//
// A request abandoned by then (its context cancelled) is what the client
// gave up on after sending it: S3 may still store it, and the emulator stores
// any request it received, so it is stored here once a later save of the
// partial manifest is, as such a request is stored after the one sent after
// it. A request still wanted is sent then.
type slowFirstPartialSave struct {
	next    http.RoundTripper
	release chan struct{}

	mu        sync.Mutex
	files     int           // direct file PUTs let through
	saves     int           // partial-manifest PUTs seen
	held      chan struct{} // closed once the first save's PUT is held
	later     chan struct{} // closed once a later save is stored
	laterOnce sync.Once
	firstBody []byte
	abandoned atomic.Bool
	late      sync.WaitGroup
}

func newSlowFirstPartialSave(next http.RoundTripper) *slowFirstPartialSave {
	return &slowFirstPartialSave{next: next, release: make(chan struct{}), held: make(chan struct{}),
		later: make(chan struct{})}
}

func (s *slowFirstPartialSave) RoundTrip(r *http.Request) (*http.Response, error) {
	switch {
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/"+DirectFilesSegment+"/"):
		s.mu.Lock()
		s.files++
		wait := s.files > 1
		s.mu.Unlock()
		if wait {
			select {
			case <-s.held:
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
	if !first {
		resp, err := s.next.RoundTrip(r)
		if err == nil && resp.StatusCode == http.StatusOK {
			s.laterOnce.Do(func() { close(s.later) })
		}
		return resp, err
	}

	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.firstBody = body
	s.mu.Unlock()
	close(s.held)
	select {
	case <-s.release:
	case <-r.Context().Done():
	}
	resend := func(ctx context.Context) (*http.Response, error) {
		again := r.Clone(ctx)
		again.Body = io.NopCloser(bytes.NewReader(body))
		again.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		again.ContentLength = int64(len(body))
		return s.next.RoundTrip(again)
	}
	if r.Context().Err() == nil {
		return resend(r.Context())
	}
	s.abandoned.Store(true)
	s.late.Add(1)
	go func() {
		defer s.late.Done()
		select {
		case <-s.later:
		case <-time.After(30 * time.Second):
			return
		}
		if resp, err := resend(context.Background()); err == nil {
			_ = resp.Body.Close()
		}
	}()
	return nil, r.Context().Err()
}

// storedFilesIn returns how many files the partial manifest data records as
// stored.
func storedFilesIn(t *testing.T, data []byte) int {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	raw, err := io.ReadAll(zr)
	require.NoError(t, err)
	var m manifest.Manifest
	require.NoError(t, json.Unmarshal(raw, &m))
	return len(storedDirectFiles(&m))
}

// TestInterrupt_ThePartialManifestIsTheLastSnapshot pins #1779, the flake of
// TestCleanupOnFailure_ResumedDirectUploadKeepsRecordedFiles: an interrupted
// upload's partial manifest recorded 1 of the 3 files it had stored, though
// the save the interrupt makes recorded all 3. The save the first stored file
// starts was still sending when the interrupt cancelled it. The request was
// abandoned, not undone: the emulator stores a request it received, after the
// interrupt's own save, and S3 may too. The save in flight now runs to its
// end before the interrupt's, so the interrupt's snapshot is the last one
// written.
func TestInterrupt_ThePartialManifestIsTheLastSnapshot(t *testing.T) {
	const files, n = 8, 3
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "r", files, 4*1024)
	prefix := fmt.Sprintf("interrupt-last-snapshot-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	slow := newSlowFirstPartialSave(http.DefaultTransport)
	gate := &directPutGate{next: slow, allow: n}
	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3Client: f.client(gate), S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, DirectUploadWorkers: 2,
		ForceDirectUpload: true, EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = runClosed(ctx, p, src)
	}()

	select {
	case <-slow.held:
	case <-time.After(30 * time.Second):
		t.Fatal("the first save of the partial manifest was never sent")
	}
	require.Eventually(t, func() bool {
		_, done, held := gate.state()
		return done == n && held > 0
	}, 30*time.Second, 10*time.Millisecond, "the run must store %d files and be holding the next", n)
	builder := p.manifestBuilder.(*manifest.Builder)
	require.Eventually(t, func() bool {
		snap, err := builder.SnapshotJSON()
		var m manifest.Manifest
		return err == nil && json.Unmarshal(snap.JSON, &m) == nil && len(storedDirectFiles(&m)) == n
	}, 10*time.Second, 5*time.Millisecond, "the stored files must be recorded before the interrupt")
	slow.mu.Lock()
	first := slow.firstBody
	slow.mu.Unlock()
	require.Equal(t, 1, storedFilesIn(t, first), "the save in flight records the first file only")

	cancel()
	close(slow.release)
	select {
	case <-finished:
	case <-time.After(60 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	done := make(chan struct{})
	go func() { slow.late.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the abandoned save was never stored")
	}

	pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err, "the interrupted run must save its partial manifest")
	assert.Len(t, storedDirectFiles(pm), n, "the partial manifest records every stored file")
	assert.False(t, slow.abandoned.Load(), "the interrupt abandons no save in flight")
}
