//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUpload_ChunkSizesAreTheBytesArchived pins #1820 end to end. A file
// archived at a size other than the scan's (#910) left the chunk's
// uncompressed size, its shard's, the manifest's compression ratio and the
// budget ledger's bytes at the scan's sum. Here b.dat grows from 1 byte to
// 1 MiB of random bytes after the scan, so validation also said the chunk's
// compressed size exceeds its uncompressed size. They now hold the bytes
// archived, which the file entries record. The resume state's completed
// bytes stay in the scan's measure, as its total is.
func TestUpload_ChunkSizesAreTheBytesArchived(t *testing.T) {
	bucket := os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	ctx := context.Background()
	awsCfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	require.NoError(t, err)
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = substrateURL != "" })

	grown := make([]byte, 1<<20)
	_, err = rand.Read(grown)
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		files int
	}{{"streaming path", 2}, {"parallel path", 4}} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			var scanned int64
			for i := 0; i < tc.files; i++ {
				data := bytes.Repeat([]byte{byte('a' + i)}, 1000)
				if i == 1 {
					data = []byte("b")
				}
				require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("%c.dat", 'a'+i)), data, 0o600))
				scanned += int64(len(data))
			}
			// After the scan has read each file, and before it is archived: a.dat
			// shrinks and b.dat grows.
			after := map[string][]byte{"a.dat": []byte("cargoship-test 1820: now short\n"), "b.dat": grown}
			changed := map[string]bool{}

			cfg := DefaultUploadConfig()
			cfg.ScannerWorkers, cfg.ArchiverWorkers, cfg.UploaderWorkers = 1, 1, 1
			cfg.S3Bucket, cfg.S3Prefix, cfg.S3Region, cfg.S3Client = bucket, fmt.Sprintf("sizes-1820-%d", time.Now().UnixNano()), region, client
			cfg.SourcePath = src
			RequireChunkedUpload(cfg)
			p, err := NewPipeline(cfg)
			require.NoError(t, err)
			p.scanVisited = func(path string) {
				name := filepath.Base(path)
				if data, ok := after[name]; ok && !changed[name] {
					changed[name] = true
					require.NoError(t, os.WriteFile(path, data, 0o600))
				}
			}
			result, err := runClosed(ctx, p, src)
			require.NoError(t, err)
			require.True(t, result.Success, "errors: %v", result.Errors)
			require.True(t, changed["a.dat"] && changed["b.dat"], "the walk visits both: %v", changed)

			m, err := manifest.DownloadFromS3(ctx, client, bucket, cfg.S3Prefix, result.UploadID)
			require.NoError(t, err)
			var archived int64
			for _, f := range m.Files {
				archived += f.Size
			}
			require.Equal(t, scanned-1000-1+int64(len(after["a.dat"])+len(grown)), archived,
				"the file entries record the bytes archived (#910)")

			var uncompressed, stored, sharded int64
			for _, c := range m.Chunks {
				uncompressed += c.UncompressedSize
				stored += c.CompressedSize
			}
			for _, s := range m.Shards {
				sharded += s.UncompressedSize
			}
			assert.Equal(t, archived, uncompressed, "the chunks' uncompressed size is the bytes archived, not the scan's %d", scanned)
			assert.Equal(t, archived, sharded, "and so is the shards'")
			assert.InDelta(t, float64(stored)/float64(archived), m.CompressionRatio, 1e-9, "compression_ratio is over the bytes archived")
			for _, w := range manifest.NewValidator(m).Validate().Warnings {
				assert.NotContains(t, w.Message, "compressed size exceeds", "%s", w.Error())
			}

			var ledger int64
			for _, c := range result.StoredByClass {
				ledger += c.Bytes
			}
			assert.Equal(t, archived, ledger, "the budget ledger counts the bytes archived")
			assert.Equal(t, scanned, result.Progress.StoredBytes,
				"the resume state's completed bytes are in the scan's measure, as its total is")
			assert.False(t, strings.Contains(fmt.Sprint(result.Errors), "changed"), "%v", result.Errors)
		})
	}
}

// TestUpload_DirectSizesAreTheBytesSent pins #1822 review round 1 (I1) end to
// end. A file uploaded as its own object is sent at its size when it is read,
// and its manifest entry records that size (#1015), but the budget ledger and
// Result.TotalBytes kept the scan's size, and nothing warned: the review's
// probe scanned 4000 bytes, recorded 1051576, and said nothing. They now
// count the bytes sent, and the upload warns of the file.
func TestUpload_DirectSizesAreTheBytesSent(t *testing.T) {
	bucket := os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	ctx := context.Background()
	awsCfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	require.NoError(t, err)
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = substrateURL != "" })

	src := t.TempDir()
	for _, name := range []string{"a.dat", "b.dat"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), bytes.Repeat([]byte("s"), 4000), 0o600))
	}
	grown := make([]byte, 1_051_576)
	_, err = rand.Read(grown)
	require.NoError(t, err)
	after := map[string][]byte{"a.dat": grown}
	changed := map[string]bool{}

	cfg := DefaultUploadConfig()
	cfg.ScannerWorkers, cfg.UploaderWorkers = 1, 1
	cfg.S3Bucket, cfg.S3Prefix, cfg.S3Region, cfg.S3Client = bucket, fmt.Sprintf("direct-sizes-1822-%d", time.Now().UnixNano()), region, client
	cfg.SourcePath = src
	cfg.ForceDirectUpload = true
	p, err := NewPipeline(cfg)
	require.NoError(t, err)
	p.scanVisited = func(path string) {
		name := filepath.Base(path)
		if data, ok := after[name]; ok && !changed[name] {
			changed[name] = true
			require.NoError(t, os.WriteFile(path, data, 0o600))
		}
	}
	var result *Result
	said := captureStderr(t, func() {
		result, err = runClosed(ctx, p, src)
	})
	require.NoError(t, err)
	require.True(t, result.Success, "errors: %v", result.Errors)
	require.True(t, changed["a.dat"], "the walk visits a.dat")

	m, err := manifest.DownloadFromS3(ctx, client, bucket, cfg.S3Prefix, result.UploadID)
	require.NoError(t, err)
	require.True(t, m.IsDirectUpload(), "the files are stored as their own objects")
	var recorded int64
	for _, f := range m.Files {
		recorded += f.Size
	}
	require.Equal(t, int64(len(grown)+4000), recorded, "the file entries record the bytes sent (#1015)")

	var ledger int64
	for _, c := range result.StoredByClass {
		ledger += c.Bytes
	}
	assert.Equal(t, recorded, ledger, "the budget ledger counts the bytes sent, not the scan's 8000")
	assert.Equal(t, recorded, result.TotalBytes, "and so does the result's total")
	assert.Equal(t, int64(8000), result.Progress.StoredBytes,
		"the resume state's completed bytes are in the scan's measure, as its total is")
	assert.Equal(t, 1, strings.Count(said, fmt.Sprintf("%q changed size during the upload (4000 bytes when scanned, %d when read)",
		filepath.Join(src, "a.dat"), len(grown))), said)
}
