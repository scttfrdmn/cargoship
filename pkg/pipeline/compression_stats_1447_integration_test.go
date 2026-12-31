//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// writeCompressibleFiles writes n text files of about size bytes that zstd
// shrinks a lot.
func writeCompressibleFiles(t *testing.T, dir string, n, size int) {
	t.Helper()
	line := "cargoship-test compressible line, the same every time\n"
	body := strings.Repeat(line, size/len(line)+1)[:size]
	for i := 0; i < n; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("doc%03d.txt", i)), []byte(body), 0o600))
	}
}

// TestUpload_RecordsTheCompressionItAchieved pins #1447: a manifest's
// compression_ratio and compression_level were placeholders, 1.0 and 3, set
// when the pipeline started and never updated, so info, list and cost upload
// said a 9.7 MB upload stored as 2.7 kB was stored at 100%. The ratio is now
// the chunks' stored bytes over their files' bytes, and the level the one the
// chunks were compressed at.
func TestUpload_RecordsTheCompressionItAchieved(t *testing.T) {
	e := newCollisionEnv(t)
	for _, tc := range []struct {
		name  string
		level int // --compression-level; 0 is content-aware
	}{
		{"content-aware", 0},
		{"--compression-level 9", 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			writeCompressibleFiles(t, src, 40, 64<<10)
			prefix := fmt.Sprintf("compression-stats-%d", time.Now().UnixNano())
			uploadID := fmt.Sprintf("20261204-%d", time.Now().UnixNano())
			p, err := NewPipeline(&PipelineConfig{
				ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
				S3Bucket: e.bucket, S3Prefix: prefix, S3Region: e.region,
				UseRealS3: true, S3Client: e.plain, S3PartSize: 5 << 20,
				UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
				PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
				SourcePath: src, DirectUploadMaxFiles: 1, CompressionLevel: tc.level,
				ChunkingConfig: &chunking.ChunkingConfig{
					Workers: 2, AvailableMemory: 1 << 30,
					TargetChunkSize: 512 << 10, MinChunkSize: 256 << 10, MaxChunkSize: 512 << 10,
				},
				EnableMultiPrefix: true, ShardCount: 2, WorkersPerPrefix: 1,
			})
			require.NoError(t, err)
			r, err := runClosed(context.Background(), p, src)
			require.NoError(t, err)
			require.True(t, r.Success, "%v", r.Errors)

			m, err := manifest.DownloadFromS3(context.Background(), e.plain, e.bucket, prefix, uploadID)
			require.NoError(t, err)
			require.NotEmpty(t, m.Chunks)
			var stored, original int64
			for _, c := range m.Chunks {
				require.True(t, strings.HasSuffix(c.S3Key, ".tar.zst"), "text compresses: %s", c.S3Key)
				stored += c.CompressedSize
				original += c.UncompressedSize
			}
			want := float64(stored) / float64(original)
			assert.InDelta(t, want, m.CompressionRatio, 1e-9, "compression_ratio must be the chunks' stored over original bytes")
			assert.Less(t, m.CompressionRatio, 0.5, "repeated text shrinks by more than half")
			if tc.level != 0 {
				assert.Equal(t, tc.level, m.CompressionLevel, "every chunk was compressed at the pinned level")
			} else {
				assert.Contains(t, []int{1, 3, 6, 9}, m.CompressionLevel, "a content-aware tier")
			}
			assert.False(t, m.PlaceholderCompression(), "the values are measured, not placeholders")
		})
	}
}
