//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestInterruptedUpload_StateRecordsTheAccessTimesOfUnstoredFilesOnly pins
// #1851 through a real run: an --auto-tier upload interrupted after its first
// chunk is stored and recorded in a saved partial manifest. Its local resume
// state recorded the access time of every file the scan reached, the stored
// ones too, so on a large source it grew without bound. It now records only
// the files the partial manifest doesn't record as stored, which are what a
// resume uploads.
//
// The resume, which loads the records as `cargoship resume` does, then tiers
// every file it uploads by the first run's access times, though each was read
// since: every object is DEEP_ARCHIVE. A record dropped too soon would tier
// its file STANDARD.
func TestInterruptedUpload_StateRecordsTheAccessTimesOfUnstoredFilesOnly(t *testing.T) {
	const files = 200
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "a", files, 40*1024) // several 1 MiB chunks
	old := time.Now().Add(-400 * 24 * time.Hour)
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	require.Len(t, entries, files)
	for _, e := range entries {
		require.NoError(t, os.Chtimes(filepath.Join(src, e.Name()), old, old))
	}
	prefix := fmt.Sprintf("resume-atimes-bound-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.DeleteState(uploadID) })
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
		S3StorageClass: string(types.StorageClassStandard), TierSelector: autoTierSelector(),
		TierChunkingStrategy: "youngest-file", // the CLI's default
	}

	// The first run stores its first chunk, saves the partial manifest that
	// records it, and is interrupted while it sends the others.
	hold := &holdAfterFirstMatch{next: http.DefaultTransport, marker: "/chunk-"}
	first := base
	first.S3Client = f.client(hold)
	RequireChunkedUpload(&first)
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = p.Run(ctx, src)
	}()
	partial := manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ)
	require.Eventually(t, func() bool {
		if hold.heldRequests() == 0 {
			return false
		}
		_, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(partial)})
		return err == nil
	}, 30*time.Second, 10*time.Millisecond, "the first run must save a partial manifest and be holding a chunk")
	cancel()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}

	m, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	stored := map[string]bool{}
	for _, c := range m.Chunks {
		for _, path := range c.FilePaths {
			stored[scanRelPath(src, filepath.FromSlash(path))] = true
		}
	}
	require.NotEmpty(t, stored, "the partial manifest records the first chunk")
	require.Less(t, len(stored), files, "and not the others")
	st, err := resume.LoadState(uploadID)
	require.NoError(t, err)
	require.NotNil(t, st.Settings)
	require.NotNil(t, st.Settings.Tier)
	records := st.Settings.Tier.AccessRecords
	var storedRecorded, unstoredMissing []string
	for _, e := range entries {
		_, recorded := records[e.Name()]
		switch {
		case stored[e.Name()] && recorded:
			storedRecorded = append(storedRecorded, e.Name())
		case !stored[e.Name()] && !recorded:
			unstoredMissing = append(unstoredMissing, e.Name())
		}
	}
	assert.Empty(t, storedRecorded, "the state records no file the saved partial manifest records as stored")
	assert.Empty(t, unstoredMissing, "and every other file")
	assert.Equal(t, files-len(stored), len(records), "the records")

	// Read since: accessed now, so without the records the rule picks
	// STANDARD for every file.
	now := time.Now()
	for _, e := range entries {
		require.NoError(t, os.Chtimes(filepath.Join(src, e.Name()), now, old))
	}
	cfg := resumeConfig(t, base, uploadID)
	KeepRecordedAccesses(cfg.TierSelector, st) // as `cargoship resume` loads them
	cfg.S3Client = f.plain
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := p.Run(f.ctx, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	classes := classesUnder(t, f, prefix, uploadID)
	require.NotEmpty(t, classes)
	for class, total := range classes {
		assert.Equal(t, types.StorageClassDeepArchive, class, "%d objects", total.Objects)
	}
	final, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	assert.Len(t, final.Files, files)
}
