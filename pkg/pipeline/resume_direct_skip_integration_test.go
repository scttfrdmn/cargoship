//go:build integration

package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// directPutGate counts the PUTs of direct file objects (keys under /files/).
// With allow >= 0 it lets the first allow of them through and holds the rest
// until their request is cancelled: an upload that stored allow files and is
// still sending the others.
type directPutGate struct {
	next  http.RoundTripper
	allow int // -1: let every PUT through

	mu   sync.Mutex
	sent []string // object paths whose PUT was let through
	done int      // of those, PUTs S3 answered with success
	held int
}

func (g *directPutGate) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/"+DirectFilesSegment+"/") {
		return g.next.RoundTrip(r)
	}
	g.mu.Lock()
	hold := g.allow >= 0 && len(g.sent) >= g.allow
	if hold {
		g.held++
	} else {
		g.sent = append(g.sent, r.URL.Path)
	}
	g.mu.Unlock()
	if hold {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	resp, err := g.next.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusOK {
		g.mu.Lock()
		g.done++
		g.mu.Unlock()
	}
	return resp, err
}

func (g *directPutGate) state() (sent []string, done, held int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.sent...), g.done, g.held
}

// storedDirectFiles returns the paths of the files the builder has recorded as
// stored (an S3 key set).
func storedDirectFiles(m *manifest.Manifest) map[string]string {
	stored := map[string]string{}
	for _, f := range m.Files {
		if f.S3Key != "" {
			stored[f.Path] = f.S3Key
		}
	}
	return stored
}

// TestResume_DirectSkipsStoredFiles pins #1318: a resumed direct upload sent
// every file again, though the partial manifest records the files the
// interrupted run stored. The chunked path skips a stored chunk (#904); direct
// mode now skips a stored file, so the resume PUTs only the files that are
// left.
//
// Put, Get, Head, List and Delete only.
func TestResume_DirectSkipsStoredFiles(t *testing.T) {
	const files, storedFirst = 12, 5
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "d", files, 8*1024)
	prefix := fmt.Sprintf("resume-direct-skip-%d", time.Now().UnixNano())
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

	// The first run stores storedFirst files and is interrupted while it is
	// sending the next ones.
	gate := &directPutGate{next: http.DefaultTransport, allow: storedFirst}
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
		return done == storedFirst && held > 0
	}, 30*time.Second, 10*time.Millisecond, "the first run must store %d files and be holding the next", storedFirst)
	builder := p.manifestBuilder.(*manifest.Builder)
	require.Eventually(t, func() bool {
		snap, err := builder.SnapshotJSON() // Build would race the uploader's writes
		if err != nil {
			return false
		}
		var m manifest.Manifest
		return json.Unmarshal(snap.JSON, &m) == nil && len(storedDirectFiles(&m)) == storedFirst
	}, 10*time.Second, 5*time.Millisecond, "the stored files must be recorded before the interrupt")
	cancel()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}

	pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err, "the interrupted run must save its partial manifest")
	stored := storedDirectFiles(pm)
	require.Len(t, stored, storedFirst, "the partial manifest records the files the first run stored")

	// The resume, rebuilt as `cargoship resume` does, sends only the rest.
	counter := &directPutGate{next: http.DefaultTransport, allow: -1}
	cfg := resumeConfig(t, base, uploadID)
	cfg.S3Client = f.client(counter)
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)

	sent, _, _ := counter.state()
	var resent []string
	for _, path := range sent {
		for _, key := range stored {
			if strings.HasSuffix(path, "/"+key) {
				resent = append(resent, key)
			}
		}
	}
	sort.Strings(resent)
	assert.Empty(t, resent, "the resume must not PUT a file the interrupted run stored")
	assert.Len(t, sent, files-storedFirst, "the resume PUTs each remaining file once, and nothing else")

	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	require.Len(t, m.Files, files)
	for path, key := range stored {
		var got string
		for _, fe := range m.Files {
			if fe.Path == path {
				got = fe.S3Key
			}
		}
		assert.Equal(t, key, got, "a skipped file keeps the object the first run stored (%s)", path)
	}
	assertSingleModeNoOrphans(t, f, prefix, uploadID, true)
}
