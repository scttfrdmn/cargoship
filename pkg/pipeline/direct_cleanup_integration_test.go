//go:build integration

package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// denyDirectPut answers every PUT of a direct object whose path ends in suffix
// with S3's 403 AccessDenied, and passes everything else through.
type denyDirectPut struct {
	next   http.RoundTripper
	suffix string
	denied atomic.Int64
}

func (d *denyDirectPut) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, d.suffix) {
		return d.next.RoundTrip(r)
	}
	d.denied.Add(1)
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`
	return &http.Response{
		StatusCode: http.StatusForbidden, Status: "403 Forbidden",
		Header: http.Header{"Content-Type": []string{"application/xml"}},
		Body:   io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)),
		Request: r, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
	}, nil
}

// TestCleanupOnFailure_DirectUploadDeletesItsObjects pins #1338 for the
// pipeline: a fresh direct upload that fails deletes the objects it stored and
// its partial manifest, as a chunked one deletes its chunks. The direct
// uploader never tracked its keys, so cleanup found none and returned before
// it added the partial manifest: every stored file stayed in S3 with no final
// manifest to find it by.
func TestCleanupOnFailure_DirectUploadDeletesItsObjects(t *testing.T) {
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "f", 6, 4*1024)
	prefix := fmt.Sprintf("direct-cleanup-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	deny := &denyDirectPut{next: http.DefaultTransport, suffix: "/files/f00005.dat"}
	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3Client: f.client(deny), S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		SourcePath: src, FileChecksums: true, ForceDirectUpload: true,
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	})
	require.NoError(t, err)
	r, err := runClosed(context.Background(), p, src)
	require.NoError(t, err)
	require.False(t, r.Success)
	require.Positive(t, deny.denied.Load(), "the sixth file's PUT must have been refused")
	assert.Empty(t, f.keys(t, prefix), "a failed direct upload must leave nothing under uploads/%s/", uploadID)
	// #2880 review, round 7: S3 refused the sixth file's PUT, with a 403 to
	// each attempt, so it stored nothing of it, and the cleanup confirmed
	// the delete of the rest: S3 holds nothing of the run.
	assert.True(t, r.Cleaned, "a PUT S3 refused stored nothing")
	assert.False(t, r.SentUnanswered, "the refused PUT was answered: refused")
	assert.True(t, r.ResumeStateRemoved, "a fresh run's cleanup removes its resume state")
}

// interruptDirectAfter runs a direct upload of src under base until it has
// stored n files and is sending the next, then cancels it as SIGINT does, and
// returns the files the partial manifest records as stored (path to key).
func interruptDirectAfter(t *testing.T, f *modeFixture, base PipelineConfig, src string, n int) map[string]string {
	t.Helper()
	gate := &directPutGate{next: http.DefaultTransport, allow: n}
	first := base
	first.S3Client = f.client(gate)
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = runClosed(ctx, p, src)
	}()
	require.Eventually(t, func() bool {
		_, done, held := gate.state()
		return done == n && held > 0
	}, 30*time.Second, 10*time.Millisecond, "the first run must store %d files and be holding the next", n)
	builder := p.manifestBuilder.(*manifest.Builder)
	require.Eventually(t, func() bool {
		snap, err := builder.SnapshotJSON()
		if err != nil {
			return false
		}
		var m manifest.Manifest
		return json.Unmarshal(snap.JSON, &m) == nil && len(storedDirectFiles(&m)) == n
	}, 10*time.Second, 5*time.Millisecond, "the stored files must be recorded before the interrupt")
	cancel()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, base.S3Prefix, base.UploadID)
	require.NoError(t, err, "the interrupted run must save its partial manifest")
	stored := storedDirectFiles(pm)
	require.Len(t, stored, n)
	return stored
}

// TestCleanupOnFailure_ResumedDirectUploadKeepsRecordedFiles is #1009's rule
// for a direct upload, which #1338's cleanup must keep: a resumed run that
// fails deletes nothing the partial manifest records, neither the files the
// interrupted run stored nor the ones it stored itself, and keeps the partial
// manifest, so the next --resume finishes the upload.
func TestCleanupOnFailure_ResumedDirectUploadKeepsRecordedFiles(t *testing.T) {
	const files, storedFirst = 8, 3
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "r", files, 4*1024)
	prefix := fmt.Sprintf("direct-cleanup-resume-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, DirectUploadWorkers: 2,
		ForceDirectUpload: true, EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	}
	first := interruptDirectAfter(t, f, base, src, storedFirst)

	// The resume fails on one of the files the first run didn't store.
	var victim string
	for i := 0; i < files && victim == ""; i++ {
		name := fmt.Sprintf("r%05d.dat", i)
		if _, ok := first[filepath.ToSlash(filepath.Join(src, name))]; !ok {
			victim = name
		}
	}
	require.NotEmpty(t, victim)
	deny := &denyDirectPut{next: http.DefaultTransport, suffix: "/files/" + victim}
	cfg := resumeConfig(t, base, uploadID)
	cfg.S3Client = f.client(deny)
	p, err := NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.False(t, r.Success)
	require.Positive(t, deny.denied.Load())

	pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err, "a failed resume must keep the partial manifest")
	assert.False(t, r.ResumeStateRemoved, "and its resume state: a resume can finish it (#2880 review, round 6)")
	recorded := storedDirectFiles(pm)
	assert.Len(t, recorded, files-1, "every file but the refused one is recorded")
	for path, key := range first {
		assert.Equal(t, key, recorded[path], "the interrupted run's %s must still be recorded", path)
	}
	present := map[string]bool{}
	for _, k := range f.keys(t, prefix) {
		present[k] = true
	}
	for path, key := range recorded {
		assert.True(t, present[key], "recorded file %s must still be in S3 at %s", path, key)
	}

	// The next resume finishes the upload with nothing orphaned.
	cfg = resumeConfig(t, base, uploadID)
	cfg.S3Client = f.plain
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err = runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	assertSingleModeNoOrphans(t, f, prefix, uploadID, true)
}

// interruptAfterFirstRecorded is interruptAfterFirst that also waits until the
// builder records the first stored object (a chunk or a direct file), so the
// partial manifest the interrupt saves says how the upload stores its objects.
// Without the wait the interrupt can land while that object's PUT is in
// flight, and nothing records it.
func interruptAfterFirstRecorded(t *testing.T, p *Pipeline, hold *holdAfterFirstMatch, src string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = runClosed(ctx, p, src)
	}()
	require.Eventually(t, func() bool { return hold.heldRequests() > 0 }, 30*time.Second, 10*time.Millisecond,
		"the first run must store one object and be holding the next")
	builder := p.manifestBuilder.(*manifest.Builder)
	require.Eventually(t, func() bool {
		snap, err := builder.SnapshotJSON()
		if err != nil {
			return false
		}
		var m manifest.Manifest
		return json.Unmarshal(snap.JSON, &m) == nil && (len(m.Chunks) > 0 || len(storedDirectFiles(&m)) > 0)
	}, 30*time.Second, 5*time.Millisecond, "the first stored object must be recorded before the interrupt")
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

// legacyResumeConfig is resumeConfig for a resume state saved before #1282,
// which recorded no transfer mode: every state v0.46.0 and earlier wrote.
func legacyResumeConfig(t *testing.T, base PipelineConfig, uploadID string) *PipelineConfig {
	t.Helper()
	st, err := resume.LoadState(uploadID)
	require.NoError(t, err, "the interrupted run must have saved its state")
	require.NotNil(t, st.Settings)
	st.Settings.TransferMode = ""
	require.NoError(t, resume.SaveState(st))
	return resumeConfig(t, base, uploadID)
}

// TestResume_LegacyStateKeepsDirectMode pins #1338's follow-on: with no mode in
// the state, a resume chose again, so an upload forced direct on a tree the
// automatic choice packs was resumed into chunks, and the objects the first
// run stored under files/ were orphaned (billed, and never named by `delete`
// of the chunked manifest). The partial manifest says how the stored objects
// were written, and the resume now keeps that.
func TestResume_LegacyStateKeepsDirectMode(t *testing.T) {
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "b", 4, 6<<20) // 6 MiB average: automatic mode packs
	prefix := fmt.Sprintf("resume-legacy-direct-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, DirectUploadWorkers: 1,
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	}
	hold := &holdAfterFirstMatch{next: http.DefaultTransport, marker: "/files/"}
	first := base
	first.S3Client = f.client(hold)
	first.ForceDirectUpload = true // --force-direct-upload
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	interruptAfterFirstRecorded(t, p, hold, src)

	cfg := legacyResumeConfig(t, base, uploadID)
	cfg.S3Client = f.plain
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	assertSingleModeNoOrphans(t, f, prefix, uploadID, true)
}

// TestResume_LegacyStateKeepsChunkedMode is the other direction: an upload
// packed into chunks (--direct-upload=false on a tree small enough for direct
// mode) and resumed from a state with no mode was re-sent as direct objects,
// which left its stored chunks referenced by no file.
func TestResume_LegacyStateKeepsChunkedMode(t *testing.T) {
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "a", 200, 40*1024) // small: automatic mode picks direct
	prefix := fmt.Sprintf("resume-legacy-chunked-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
		},
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
	}
	hold := &holdAfterFirstMatch{next: http.DefaultTransport, marker: "/chunk-"}
	first := base
	first.S3Client = f.client(hold)
	RequireChunkedUpload(&first) // --direct-upload=false
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	interruptAfterFirstRecorded(t, p, hold, src)

	cfg := legacyResumeConfig(t, base, uploadID)
	cfg.S3Client = f.plain
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	assertSingleModeNoOrphans(t, f, prefix, uploadID, false)
}

// landFirstThenHold forwards the first PUT whose path contains marker, so its
// object lands in S3, and then holds the response until the request is
// cancelled: the run is interrupted with that PUT in flight, so nothing
// records the object. Every later such PUT is held without being forwarded.
type landFirstThenHold struct {
	next   http.RoundTripper
	marker string
	mu     sync.Mutex
	path   string        // the first PUT's path
	landed chan struct{} // closed once its object is stored
}

func newLandFirstThenHold(marker string) *landFirstThenHold {
	return &landFirstThenHold{next: http.DefaultTransport, marker: marker, landed: make(chan struct{})}
}

func (h *landFirstThenHold) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, h.marker) {
		return h.next.RoundTrip(r)
	}
	h.mu.Lock()
	first := h.path == ""
	if first {
		h.path = r.URL.Path
	}
	h.mu.Unlock()
	if first {
		resp, err := h.next.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("the first PUT of %s failed: %s", h.path, resp.Status)
		}
		close(h.landed)
	} else if r.Body != nil {
		_ = r.Body.Close()
	}
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// key is the landed object's key under prefix, from the PUT's path, which is
// /bucket/key path-style and /key virtual-hosted.
func (h *landFirstThenHold) key(t *testing.T, prefix string) string {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	i := strings.Index(h.path, "/"+prefix+"/")
	require.GreaterOrEqual(t, i, 0, "the PUT %s is not under %s/", h.path, prefix)
	return h.path[i+1:]
}

// interruptWithFirstPutInFlight runs p until hold has stored the first object
// it lets through, then cancels it as SIGINT does in the CLI, while that PUT's
// response is still held, and checks the interrupted run left that object in
// S3 with nothing recording it. With nothing stored, the run saves no partial
// manifest (#1318), so a resume finds none and starts afresh under the same
// upload ID; a partial manifest that did exist would record nothing either.
func interruptWithFirstPutInFlight(t *testing.T, f *modeFixture, p *Pipeline, hold *landFirstThenHold, src string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = runClosed(ctx, p, src)
	}()
	select {
	case <-hold.landed:
	case <-time.After(30 * time.Second):
		t.Fatal("the first run never stored an object")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	prefix := p.config.S3Prefix
	assert.Contains(t, f.keys(t, prefix), hold.key(t, prefix), "the in-flight PUT's object must be in S3")
	pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, p.config.UploadID)
	if err != nil {
		require.True(t, isNoSuchKeyErr(err), "reading the partial manifest: %v", err)
		return
	}
	require.Empty(t, pm.Chunks, "nothing may record the in-flight object")
	require.Empty(t, storedDirectFiles(pm), "nothing may record the in-flight object")
}

// TestResume_LegacyStateFirstPutInFlightKeepsDirectMode pins the resume half
// of #1359. A state saved by v0.46 or earlier records no transfer mode, and
// when the run was interrupted while its first PUT was in flight, the partial
// manifest records no stored object either (#1338 reads the mode from those).
// The resume chose the mode again, and choosing the other one orphaned the
// object that PUT had stored. Here an upload forced direct, on a tree the
// automatic choice packs, was resumed into chunks, and its first file's object
// under files/ was left with no file pointing at it. The resume now lists the
// upload's objects once and keeps the mode it finds them stored in.
func TestResume_LegacyStateFirstPutInFlightKeepsDirectMode(t *testing.T) {
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "b", 4, 6<<20) // 6 MiB average: automatic mode packs
	prefix := fmt.Sprintf("resume-legacy-inflight-direct-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, DirectUploadWorkers: 1,
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	}
	hold := newLandFirstThenHold("/files/")
	first := base
	first.S3Client = f.client(hold)
	first.ForceDirectUpload = true // --force-direct-upload
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	interruptWithFirstPutInFlight(t, f, p, hold, src)

	cfg := legacyResumeConfig(t, base, uploadID)
	cfg.S3Client = f.plain
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	assertSingleModeNoOrphans(t, f, prefix, uploadID, true)
}

// TestResume_LegacyStateFirstPutInFlightKeepsChunkedMode is the other way: an
// upload packed into chunks (--direct-upload=false on a tree small enough for
// direct mode), interrupted while its first chunk's PUT was in flight, was
// resumed as direct objects, which left that chunk referenced by nothing.
func TestResume_LegacyStateFirstPutInFlightKeepsChunkedMode(t *testing.T) {
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "a", 200, 40*1024) // small: automatic mode picks direct
	prefix := fmt.Sprintf("resume-legacy-inflight-chunked-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
		},
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
	}
	hold := newLandFirstThenHold("/chunk-")
	first := base
	first.S3Client = f.client(hold)
	RequireChunkedUpload(&first) // --direct-upload=false
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	interruptWithFirstPutInFlight(t, f, p, hold, src)

	cfg := legacyResumeConfig(t, base, uploadID)
	cfg.S3Client = f.plain
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	assertSingleModeNoOrphans(t, f, prefix, uploadID, false)
}
