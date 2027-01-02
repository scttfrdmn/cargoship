//go:build integration

package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_RemovesTheStoppedRunsObjectOfAFileItLeavesOut is #2311's
// sibling in a resume. A direct file the stopped run stored, and that
// changed before the resume, is sent again. When it changes during each of
// those PUTs, and each is refused (BadDigest), it is left out (#1766), and
// its entry, carried over from the partial manifest, is dropped from the
// final manifest. The stopped run's object at its key is then named by no
// manifest. The sweep kept it, as a key this run sent (sweepKeeps), and
// deleteSkippedObjects had nothing to delete, as no PUT of this run stored
// one: it stayed, neither deleted nor counted. The sweep now removes it, as
// it removes any object a stopped run left that no manifest names.
//
// The transport refuses the resume's PUTs (rewriteOnPut), on the emulator
// and on real S3 alike, so the sweep is what removes it on both. Left to S3,
// real S3 over TLS, which stores a body that changes as it is sent, stored
// them, and deleteSkippedObjects removed the object, not the sweep (#2602).
func TestResume_RemovesTheStoppedRunsObjectOfAFileItLeavesOut(t *testing.T) {
	const files, storedFirst, size = 6, 3, 8 * 1024
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "d", files, size)
	prefix := fmt.Sprintf("resume-left-out-2311-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, DirectUploadWorkers: 1,
		ForceDirectUpload: true, EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	}

	// The first run stores storedFirst files and is interrupted while it is
	// sending the next one.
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
	var path, key string
	for p, k := range storedDirectFiles(pm) {
		if path == "" || p < path {
			path, key = p, k
		}
	}
	// It changed after the stop, so the resume sends it again, and it
	// changes as each PUT is sent, each of which is refused.
	at := time.Now().Add(-30 * time.Minute)
	require.NoError(t, os.Chtimes(path, at, at))
	suffix := "/" + DirectFilesSegment + "/" + filepath.Base(path)
	puts := &rewriteOnPut{t: t, next: http.DefaultTransport, suffix: suffix, path: path, size: size, mtime: at}
	// The sweep keeps what S3 dates from the second the resume started on,
	// by S3's clock (#2203), so the resume starts three seconds after S3
	// dated the stopped run's object, as the #2052 sweep test waits.
	wait := time.Until(time.Now().Truncate(time.Second).Add(1100 * time.Millisecond))
	if s3Wait := time.Until(f.lastModified(t, prefix+"/", suffix).Truncate(time.Second).Add(3100 * time.Millisecond)); s3Wait > wait {
		wait = s3Wait
	}
	time.Sleep(wait)
	cfg := resumeConfig(t, base, uploadID)
	cfg.S3Client = f.client(puts)
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	assert.Equal(t, map[string]SkipReason{filepath.Base(path): SkipChanged}, skippedReasons(r.SkippedFiles))
	assert.Equal(t, 3, puts.puts, "the resume sent it three times")

	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	assert.Len(t, m.Files, files-1, "the manifest lists every file but the one left out")
	for _, fe := range m.Files {
		assert.NotEqual(t, key, fe.S3Key, "no entry names the stopped run's object of the file left out")
	}
	_, err = f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
	assert.Error(t, err, "the stopped run's object of the file left out, which no manifest names, is removed")
	assert.Equal(t, int64(1), r.Swept.Objects, "the sweep removed it")
	assert.Equal(t, int64(size), r.Swept.Bytes)
	assert.Zero(t, r.Undeleted.Objects)
}
