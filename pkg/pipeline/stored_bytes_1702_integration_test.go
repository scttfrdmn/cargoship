//go:build integration

package pipeline

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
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
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// writeHexFiles writes n text files of size bytes under dir, random bytes in
// hex, which zstd compresses to about half and the chunker can't pack into
// one chunk, as it does text that compresses to nothing.
func writeHexFiles(t *testing.T, dir string, n, size int) {
	t.Helper()
	for i := 0; i < n; i++ {
		raw := make([]byte, size/2)
		_, err := rand.Read(raw)
		require.NoError(t, err)
		body := fmt.Sprintf("cargoship-test 1702 %05d\n", i) + hex.EncodeToString(raw)
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("h%05d.txt", i)), []byte(body[:size]), 0o600))
	}
}

// storedSizesUnder is the bytes S3 stores of the upload's data objects in
// each class, by HeadObject: every object under uploads/<id>/ but its
// manifests.
func storedSizesUnder(t *testing.T, f *modeFixture, prefix, uploadID string) map[types.StorageClass]int64 {
	t.Helper()
	base := manifest.UploadKey(prefix, uploadID, "")
	out, err := f.plain.ListObjectsV2(f.ctx, &s3.ListObjectsV2Input{Bucket: aws.String(f.bucket), Prefix: aws.String(base)})
	require.NoError(t, err)
	got := map[types.StorageClass]int64{}
	for _, o := range out.Contents {
		key := aws.ToString(o.Key)
		if !strings.Contains(strings.TrimPrefix(key, base), "/") { // a manifest, beside files/ and shard-N/
			continue
		}
		h, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
		require.NoError(t, err, key)
		class := h.StorageClass
		if class == "" {
			class = types.StorageClassStandard
		}
		got[class] += aws.ToInt64(h.ContentLength)
	}
	return got
}

// assertStoredIsWhatS3Stores checks that r counts what S3 stores of the
// upload in each class (ClassTotal.Stored), and in all (Result.StoredBytes),
// less than its files' bytes for a chunked upload of compressible data. And,
// where the manifest records the chunks (sharded: the single-prefix
// uploader, which only this package's tests use, records none), that it is
// their compressed sizes, and the manifest's stored bytes.
func assertStoredIsWhatS3Stores(t *testing.T, f *modeFixture, prefix, uploadID string, r *Result, direct, sharded bool) {
	t.Helper()
	s3Has := storedSizesUnder(t, f, prefix, uploadID)
	require.NotEmpty(t, s3Has)
	stored, total := map[types.StorageClass]int64{}, int64(0)
	for class, c := range r.StoredByClass {
		stored[class] = c.Stored
	}
	for _, n := range s3Has {
		total += n
	}
	assert.Equal(t, s3Has, stored, "each class's stored bytes are what S3 stores in it")
	assert.Equal(t, total, r.StoredBytes(), "and all of them")

	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	var files int64
	for _, fe := range m.Files {
		files += fe.Size
	}
	if direct {
		assert.Equal(t, files, total, "a direct object holds its file as it is")
		assert.Equal(t, total, manifest.UploadStoredBytes(m), "the manifest's stored bytes are what S3 stores")
		return
	}
	assert.Less(t, total, files, "compressible data stores less than its files' bytes")
	if !sharded {
		return
	}
	var compressed int64
	for _, c := range m.Chunks {
		compressed += c.CompressedSize
	}
	assert.Equal(t, compressed, total, "the chunks' compressed sizes")
	assert.Equal(t, total, manifest.UploadStoredBytes(m), "the manifest's stored bytes are what S3 stores")
}

// TestUpload_StoredBytesAreWhatS3Stores pins the pipeline half of #1702: the
// budget prices an upload's storage on the bytes S3 stores, so the run
// counts them in each class: a chunk's object, the archive bytes sent; a
// direct object, its file. Framed and unframed, through one prefix and
// sharded, and under --auto-tier. Before, it counted only the bytes
// archived, the files' sizes, so the ledger overstated compressible data's
// storage by its compression ratio.
func TestUpload_StoredBytesAreWhatS3Stores(t *testing.T) {
	for _, tc := range []struct {
		name     string
		framed   bool
		sharded  bool
		autoTier bool
		direct   bool
	}{
		{name: "unframed, one prefix"},
		{name: "unframed, sharded", sharded: true},
		{name: "framed, one prefix", framed: true},
		{name: "framed, sharded", framed: true, sharded: true},
		{name: "--auto-tier", framed: true, sharded: true, autoTier: true},
		{name: "direct", sharded: true, direct: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModeFixture(t)
			src := t.TempDir()
			writeHexFiles(t, src, 200, 40<<10)
			if tc.autoTier {
				entries, err := os.ReadDir(src)
				require.NoError(t, err)
				for i, e := range entries {
					at := time.Now().Add(-time.Duration([]int{1, 45, 120, 400}[i%4]) * 24 * time.Hour)
					require.NoError(t, os.Chtimes(filepath.Join(src, e.Name()), at, at))
				}
			}
			prefix := fmt.Sprintf("stored-1702-%d", time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			cfg := &PipelineConfig{
				ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
				S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
				UseRealS3: true, S3Client: f.plain, S3PartSize: 5 * 1024 * 1024,
				UploadID: uploadID, EnableManifest: true, SourcePath: src, FileChecksums: true,
				ChunkingConfig: &chunking.ChunkingConfig{
					Workers: 1, AvailableMemory: 1 << 30,
					TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
				},
				S3StorageClass: string(types.StorageClassStandard),
			}
			if tc.framed {
				cfg.FrameSize = DefaultFrameSize
			}
			if tc.sharded {
				cfg.EnableMultiPrefix, cfg.ShardCount, cfg.WorkersPerPrefix = true, 4, 1
			}
			if tc.autoTier {
				cfg.TierSelector, cfg.TierChunkingStrategy = autoTierSelector(), "tier-aware"
			}
			if tc.direct {
				cfg.ForceDirectUpload = true
			} else {
				RequireChunkedUpload(cfg)
			}
			p, err := NewPipeline(cfg)
			require.NoError(t, err)
			r, err := runClosed(f.ctx, p, src)
			require.NoError(t, err)
			require.True(t, r.Success, "errors: %v", r.Errors)
			if tc.autoTier {
				require.Greater(t, len(r.StoredByClass), 1, "the chunks are in several classes, or the case tests nothing")
			}
			if !tc.direct {
				require.Greater(t, r.TotalChunks, 1, "several chunks, or the case tests little")
			}
			assertStoredIsWhatS3Stores(t, f, prefix, uploadID, r, tc.direct, tc.sharded)
		})
	}
}

// TestResume_StoredBytesCountTheChunksItSkipped pins #1702 for a resume: the
// chunk the interrupted run stored, which the resume skips, counts its
// object's size, as its manifest entry records it, and the chunks the
// resume uploads, their objects'.
func TestResume_StoredBytesCountTheChunksItSkipped(t *testing.T) {
	f := newModeFixture(t)
	src := t.TempDir()
	writeHexFiles(t, src, 200, 40<<10)
	prefix := fmt.Sprintf("resume-stored-1702-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, FrameSize: DefaultFrameSize,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
		},
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
	}
	hold := &holdAfterFirstMatch{next: http.DefaultTransport, marker: "/chunk-"}
	first := base
	first.S3Client = f.client(hold)
	RequireChunkedUpload(&first)
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	// Wait for the first chunk to be recorded, not only for the second to be
	// held: on real S3 the first one's PUT can still be in flight, and an
	// interrupt then stores nothing for the resume to skip (#2178).
	interruptAfterFirstRecorded(t, p, hold, src)

	cfg := resumeConfig(t, base, uploadID)
	cfg.S3Client = f.plain
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	require.Positive(t, r.ChunksSkipped, "the resume skips the chunk the interrupted run stored, or the case tests nothing")
	assertStoredIsWhatS3Stores(t, f, prefix, uploadID, r, false, true)
}
