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
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_DirectResendsAFileThatIsGone pins #2201 for direct mode. A
// resume skipped each file its partial manifest records stored without asking
// S3 for it, unless SkipExisting was set, which only `create upload --resume
// --skip-existing` did. A `delete` that removed some of the files' objects and
// then stopped leaves the partial manifest, so the resume after it completed
// with a manifest naming objects that were gone. The resume, rebuilt as
// `cargoship resume` does, HEADs each file it would skip, and sends again the
// ones that are gone.
func TestResume_DirectResendsAFileThatIsGone(t *testing.T) {
	const files, storedFirst, deleted = 12, 5, 2
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "d", files, 8*1024)
	prefix := fmt.Sprintf("resume-direct-gone-2201-%d", time.Now().UnixNano())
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

	pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	stored := storedDirectFiles(pm)
	require.Len(t, stored, storedFirst)
	var keys []string
	for _, key := range stored {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	gone := keys[:deleted]
	for _, key := range gone {
		_, err := f.plain.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
		require.NoError(t, err)
	}

	counter := &directPutGate{next: http.DefaultTransport, allow: -1}
	cfg := resumeConfig(t, base, uploadID)
	cfg.S3Client = f.client(counter)
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)

	sent, _, _ := counter.state()
	assert.Len(t, sent, files-storedFirst+deleted, "the resume sends the files that are left and the ones that are gone")
	for _, key := range gone {
		var resent bool
		for _, path := range sent {
			resent = resent || strings.HasSuffix(path, "/"+key)
		}
		assert.True(t, resent, "the resume must send %s again: its object is gone", key)
	}

	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	require.Len(t, m.Files, files)
	for _, fe := range m.Files {
		_, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(fe.S3Key)})
		assert.NoError(t, err, "the final manifest names %s for %s, which must be stored", fe.S3Key, fe.Path)
	}
	assertSingleModeNoOrphans(t, f, prefix, uploadID, true)
}
