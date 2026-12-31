//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUpload_FileChangedBetweenScanAndReadRestoresAndVerifies is #1741's end
// to end check of #910. A file that shrinks, and one that grows, after the
// scan has read them and before they are archived are archived as they are
// then, and the manifest records what was archived. So the restore brings
// back what was archived, byte for byte, and the checks `verify --deep` runs
// (DeepVerifier.VerifyChunks and VerifyFiles) pass. Before #910 the manifest
// kept the scan's sizes: frame restore padded the shrunk file with the next
// file's bytes, and cut the grown one short. Both archiver paths are covered
// (fewer than 3 files streams each file; 3 or more are read in parallel),
// with per-file checksums and without (--no-file-checksums, which noticed
// nothing).
func TestUpload_FileChangedBetweenScanAndReadRestoresAndVerifies(t *testing.T) {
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

	for _, tc := range []struct {
		name      string
		files     int
		checksums bool
	}{
		{"streaming path", 2, true},
		{"parallel path", 4, true},
		{"streaming path, no file checksums", 2, false},
		{"parallel path, no file checksums", 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			want := map[string][]byte{}
			for i := 0; i < tc.files; i++ {
				name := fmt.Sprintf("%c.dat", 'a'+i)
				data := bytes.Repeat([]byte{byte('a' + i)}, 1000)
				require.NoError(t, os.WriteFile(filepath.Join(src, name), data, 0o600))
				want[name] = data
			}
			// After the scan has read each file, and before it is archived: a.dat
			// shrinks and b.dat grows.
			want["a.dat"] = []byte("cargoship-test 1741: now short\n")
			want["b.dat"] = bytes.Repeat([]byte("G"), 1500)
			changed := map[string]bool{}

			cfg := DefaultUploadConfig()
			cfg.ScannerWorkers, cfg.ArchiverWorkers, cfg.UploaderWorkers = 1, 1, 1
			cfg.S3Bucket, cfg.S3Prefix, cfg.S3Region, cfg.S3Client = bucket, fmt.Sprintf("changed-1741-%d", time.Now().UnixNano()), region, client
			cfg.SourcePath = src
			cfg.FileChecksums = tc.checksums
			RequireChunkedUpload(cfg)
			p, err := NewPipeline(cfg)
			require.NoError(t, err)
			// The walk's goroutine calls this, so it reports with assert:
			// require's FailNow must run on the test's goroutine (#1834).
			p.scanVisited = func(path string) {
				name := filepath.Base(path)
				if (name == "a.dat" || name == "b.dat") && !changed[name] {
					changed[name] = true
					assert.NoError(t, os.WriteFile(path, want[name], 0o600))
				}
			}
			result, err := runClosed(ctx, p, src)
			require.NoError(t, err)
			require.True(t, result.Success, "errors: %v", result.Errors)
			require.True(t, changed["a.dat"] && changed["b.dat"], "the walk visits both: %v", changed)

			m, err := manifest.DownloadFromS3(ctx, client, bucket, cfg.S3Prefix, result.UploadID)
			require.NoError(t, err)
			require.Len(t, m.Files, tc.files)
			var targets []string
			var total int64
			for _, f := range m.Files {
				assert.Equal(t, int64(len(want[filepath.Base(f.Path)])), f.Size, "%s: the size archived, not the scan's", f.Path)
				targets = append(targets, f.Path)
				total += f.Size
			}
			assert.Equal(t, total, m.TotalBytes, "the manifest's total is its files' sizes")

			out := t.TempDir()
			stats, err := manifest.NewSelectiveExtractor(m, client, 0).SetBucket(bucket).BatchRestore(ctx, targets, out)
			require.NoError(t, err)
			assert.Equal(t, int64(tc.files), stats.Restored, "reasons: %v", stats.Errors)
			assert.Zero(t, stats.Failed, "reasons: %v", stats.Errors)
			restored := map[string][]byte{}
			require.NoError(t, filepath.Walk(out, func(p string, info os.FileInfo, err error) error {
				if err == nil && !info.IsDir() {
					b, rerr := os.ReadFile(p)
					restored[filepath.Base(p)] = b
					return rerr
				}
				return err
			}))
			for name, data := range want {
				assert.True(t, bytes.Equal(data, restored[name]), "%s restores as archived: got %d bytes, want %d", name,
					len(restored[name]), len(data))
			}

			// What `verify --deep` checks (runDeepVerify).
			v := manifest.NewDeepVerifier(m, client).SetBucket(bucket).SetPrefix(cfg.S3Prefix)
			chunks, err := v.VerifyChunks(ctx)
			require.NoError(t, err)
			// RequireChunkedUpload: the files are in chunks, so the chunk check
			// applies, and a run that stored none fails it (#1834).
			assert.True(t, chunks.Passed(), "chunks: %+v", chunks)
			files, err := v.VerifyFiles(ctx)
			require.NoError(t, err)
			assert.True(t, files.Passed(), "files: %+v", files)
			assert.Equal(t, tc.files, files.TotalFiles)
		})
	}
}
