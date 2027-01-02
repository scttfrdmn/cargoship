//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_DirectSendsATornEntryAgain pins #1628 item 4's legacy guard. A
// release from v0.47.0 to v0.51.1 recorded a direct file in three builder
// calls, the mode last, and a partial manifest saved between them recorded
// the file as stored with no mode or MD5. A resume skipped the file and kept
// that entry, so restore wrote it 0644, `dvc export` wrote no .dvc file for
// it, and sync skipped its MD5 comparison. A direct entry from v0.47.0 on
// always has a mode, so a stored one with none is torn: the resume sends the
// file again, once, and records it whole. The other stored files are still
// skipped.
func TestResume_DirectSendsATornEntryAgain(t *testing.T) {
	const files, storedFirst = 12, 5
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "d", files, 8*1024)
	prefix := fmt.Sprintf("resume-direct-torn-%d", time.Now().UnixNano())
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
		snap, err := builder.SnapshotJSON()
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

	// Tear one stored entry as such a release's save did: the key, checksum,
	// size and modification time recorded, the MD5 and the mode not.
	pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err, "the interrupted run must save its partial manifest")
	stored := storedDirectFiles(pm)
	require.Len(t, stored, storedFirst)
	var torn string
	for i := range pm.Files {
		fe := &pm.Files[i]
		if fe.S3Key == "" {
			continue
		}
		require.NotNil(t, fe.Mode, "this release records %s's mode", fe.Path)
		require.NotEmpty(t, fe.ContentHash, "and its MD5")
		fe.Mode, fe.ContentHash, torn = nil, "", fe.Path
		break
	}
	data, err := pm.ToJSONCompressed()
	require.NoError(t, err)
	_, err = f.plain.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(f.bucket),
		Key: aws.String(manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ)), Body: bytes.NewReader(data)})
	require.NoError(t, err)

	// The resume, rebuilt as `cargoship resume` does.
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
	assert.Equal(t, []string{stored[torn]}, resent, "the resume sends the torn file again, and no other stored one")
	assert.Len(t, sent, files-storedFirst+1, "the remaining files, and the torn one, each once")

	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	require.Len(t, m.Files, files)
	fi, err := os.Stat(filepath.Join(src, filepath.Base(torn)))
	require.NoError(t, err)
	for _, fe := range m.Files {
		if fe.Path != torn {
			continue
		}
		mode, ok := fe.RecordedMode()
		assert.True(t, ok, "the torn entry is recorded with a mode")
		assert.Equal(t, manifest.UnixModeBits(fi.Mode()), mode)
		assert.NotEmpty(t, fe.ContentHash, "and with an MD5")
		assert.Equal(t, stored[torn], fe.S3Key)
	}
	assertSingleModeNoOrphans(t, f, prefix, uploadID, true)
}
