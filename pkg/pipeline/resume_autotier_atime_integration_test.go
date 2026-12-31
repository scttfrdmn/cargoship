//go:build integration

package pipeline

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// failChunkZero fails every PUT of chunk 0. The tier-aware chunker numbers a
// batch's chunks in tier order, STANDARD first, so chunk 0 holds hot files and
// the cold chunks are stored.
type failChunkZero struct{ next http.RoundTripper }

func (f failChunkZero) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/chunk-0.") {
		return (&failingChunkPuts{fail: 1}).RoundTrip(r)
	}
	return f.next.RoundTrip(r)
}

// TestResume_AutoTierKeepsStoredTiers pins #1516's second half. A tier-aware
// upload groups files by the tier their access times map to before it chunks
// them. Reading a file to upload it can refresh its access time (Linux
// relatime, macOS), so when the upload was interrupted and resumed, the re-scan
// saw every file the first run read as just accessed, grouped the cold files
// with the hot ones, and so matched none of the cold chunks already stored: it
// uploaded them again, in STANDARD. The refresh is simulated here, so the test
// doesn't depend on how the host mounts its temp dir.
func TestResume_AutoTierKeepsStoredTiers(t *testing.T) {
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "cold", 80, 200*1024) // chunks are at least 5 MiB: four cold ones
	writePrefixedFiles(t, src, "hot", 40, 200*1024)  // and two hot ones
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	for _, e := range entries {
		age := time.Hour
		if strings.HasPrefix(e.Name(), "cold") {
			age = 400 * 24 * time.Hour
		}
		at := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(filepath.Join(src, e.Name()), at, at))
	}
	prefix := "resume-autotier-atime-" + time.Now().Format("150405.000000000")
	uploadID := "u-" + time.Now().Format("150405.000000000")

	newPipe := func(client *s3.Client, resume bool) *Pipeline {
		t.Helper()
		resumeID := ""
		if resume {
			resumeID = uploadID
		}
		cfg := &PipelineConfig{
			ScannerWorkers: 1, ArchiverWorkers: 2, UploaderWorkers: 2,
			S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
			UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
			UploadID: uploadID, ResumeMode: resume, ResumeUploadID: resumeID,
			EnableManifest: true, EnablePartialManifest: true, PartialManifestSaveInterval: time.Hour,
			SourcePath: src,
			ChunkingConfig: &chunking.ChunkingConfig{
				Workers: 2, AvailableMemory: 1 << 30,
				TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
			},
			EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
			S3StorageClass: string(types.StorageClassStandard),
			TierSelector:   autoTierSelector(), TierChunkingStrategy: "tier-aware",
		}
		RequireChunkedUpload(cfg)
		p, err := NewPipeline(cfg)
		require.NoError(t, err)
		return p
	}

	// Run 1 stops with chunk 0 unstored.
	r1, err := runClosed(f.ctx, newPipe(f.client(failChunkZero{next: http.DefaultTransport}), false), src)
	require.NoError(t, err)
	require.False(t, r1.Success)
	partial, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	stored, coldStored := 0, 0
	for _, c := range partial.Chunks {
		if c.UploadedAt.IsZero() {
			continue
		}
		stored++
		if len(c.FilePaths) > 0 && strings.HasPrefix(path.Base(c.FilePaths[0]), "cold") {
			coldStored++
		}
	}
	require.Greater(t, coldStored, 1, "run 1 must have stored several cold chunks")

	// What run 1's reads do to the access times where reading updates them:
	// every file now looks just read. The modification times are unchanged, so
	// the stored chunks still hold the files as they are.
	for _, e := range entries {
		p := filepath.Join(src, e.Name())
		info, err := os.Stat(p)
		require.NoError(t, err)
		require.NoError(t, os.Chtimes(p, time.Now(), info.ModTime()))
	}

	r2, err := runClosed(f.ctx, newPipe(f.plain, true), src)
	require.NoError(t, err)
	require.True(t, r2.Success, "resume errors: %v", r2.Errors)
	assert.Equal(t, stored, r2.ChunksSkipped, "every chunk run 1 stored is skipped, not uploaded again")

	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	require.Len(t, m.Files, 120)
	for _, fe := range m.Files {
		if !strings.HasPrefix(path.Base(fe.Path), "cold") {
			continue
		}
		h, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(objectKeyFor(prefix, fe.S3Key))})
		require.NoError(t, err, fe.S3Key)
		assert.Equal(t, types.StorageClassDeepArchive, h.StorageClass, "%s: stored DEEP_ARCHIVE by run 1, and kept there", path.Base(fe.Path))
	}
}
