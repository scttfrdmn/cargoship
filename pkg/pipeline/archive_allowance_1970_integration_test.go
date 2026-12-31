//go:build integration

package pipeline

import (
	"crypto/rand"
	"fmt"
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
)

// dataBytesUnder is the bytes of the upload's data objects, by HeadObject:
// every object under uploads/<id>/ but its manifests.
func dataBytesUnder(t *testing.T, f *modeFixture, prefix, uploadID string) int64 {
	t.Helper()
	base := manifest.UploadKey(prefix, uploadID, "")
	out, err := f.plain.ListObjectsV2(f.ctx, &s3.ListObjectsV2Input{Bucket: aws.String(f.bucket), Prefix: aws.String(base)})
	require.NoError(t, err)
	var n int64
	for _, o := range out.Contents {
		key := aws.ToString(o.Key)
		if !strings.Contains(strings.TrimPrefix(key, base), "/") { // a manifest, beside shard-N/
			continue
		}
		h, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
		require.NoError(t, err, key)
		n += aws.ToInt64(h.ContentLength)
	}
	return n
}

// writeRandomAs writes n files of size random bytes under dir, named with
// ext. Random bytes don't compress; a .txt name is compressed all the same,
// where the content probe stores a large .dat file as plain tar (#511).
func writeRandomAs(t *testing.T, dir, ext string, n, size int) {
	t.Helper()
	for i := 0; i < n; i++ {
		body := make([]byte, size)
		_, err := rand.Read(body)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("r%05d%s", i, ext)), body, 0o600))
	}
}

// TestArchiveAllowance_BoundsWhatAChunkedUploadStores pins #1970: the budget
// gate prices a chunked upload before it is archived, on its files' bytes, and
// for data that doesn't compress S3 stores more: each file's tar header and
// padding, each chunk's end blocks, and zstd's headers. The gate adds
// ArchiveMembers.Allowance, so it errs high: for many tiny files, where the
// headers outweigh the data, and for one large file, where zstd's do, by
// little. Framed and unframed, at the fastest and the best compression, and
// as plain tar, which a chunk of incompressible files is stored as.
func TestArchiveAllowance_BoundsWhatAChunkedUploadStores(t *testing.T) {
	for _, tc := range []struct {
		name        string
		files, size int
		ext         string
		frameSize   int64
		level       int
		// most is the most the allowance may add, as a share of the bytes.
		most float64
	}{
		{name: "many tiny files", files: 2000, size: 100, ext: ".txt", frameSize: DefaultFrameSize, level: 1},
		{name: "many tiny files, unframed, best compression", files: 2000, size: 100, ext: ".txt", level: 19},
		{name: "one large file", files: 1, size: 24 << 20, ext: ".txt", frameSize: DefaultFrameSize, level: 1, most: 0.001},
		{name: "one large file, the smallest frames", files: 1, size: 24 << 20, ext: ".txt", frameSize: 64 << 10, level: 1,
			most: 0.001},
		{name: "one large file, as plain tar", files: 1, size: 24 << 20, ext: ".dat", frameSize: DefaultFrameSize, most: 0.001},
		// #2097 re-review, Low: level 1 cuts 64 KiB blocks, each with its
		// header, which a 128 KiB block's count left 877 bytes short of.
		{name: "a very large file at level 1", files: 1, size: 128 << 20, ext: ".txt", frameSize: DefaultFrameSize, level: 1,
			most: 0.001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModeFixture(t)
			src := t.TempDir()
			writeRandomAs(t, src, tc.ext, tc.files, tc.size)
			prefix := fmt.Sprintf("allowance-1970-%d", time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			cfg := &PipelineConfig{
				ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
				S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
				UseRealS3: true, S3Client: f.plain, S3PartSize: 5 * 1024 * 1024,
				UploadID: uploadID, EnableManifest: true, SourcePath: src,
				FrameSize: tc.frameSize, CompressionLevel: tc.level,
				ChunkingConfig: &chunking.ChunkingConfig{
					Workers: 1, AvailableMemory: 1 << 30,
					TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
				},
				EnableMultiPrefix: true, ShardCount: 2, WorkersPerPrefix: 1,
				S3StorageClass: string(types.StorageClassStandard),
			}
			RequireChunkedUpload(cfg)
			p, err := NewPipeline(cfg)
			require.NoError(t, err)
			r, err := runClosed(f.ctx, p, src)
			require.NoError(t, err)
			require.True(t, r.Success, "errors: %v", r.Errors)

			stored := dataBytesUnder(t, f, prefix, uploadID)
			scanned, err := manifest.ScanLocalFiles(src)
			require.NoError(t, err)
			var raw int64
			for _, sf := range scanned {
				raw += sf.Size
			}
			require.Greater(t, stored, raw, "data that doesn't compress stores more than its bytes, or the case tests nothing")
			// #2097 re-review, Low: at the frames the run cut, as the gate
			// prices it. Left at 0, every case was bounded at 64 KiB frames.
			members := ArchiveMembersOf(src, scanned)
			members.FrameSize = tc.frameSize
			allowance := members.Allowance(raw)
			t.Logf("S3 stores %d bytes of %d in %d chunks; the allowance is %d", stored, raw, r.TotalChunks, allowance)
			assert.GreaterOrEqual(t, raw+allowance, stored, "the gate's size errs high: %d chunks", r.TotalChunks)
			if tc.most > 0 {
				assert.LessOrEqual(t, float64(allowance), tc.most*float64(raw), "and by little for a large file")
			}
		})
	}
}
