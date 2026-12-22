//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// splitBig2714 is the path the #2714 round-3 manifest records its split
// file at.
const splitBig2714 = "/src/d/big.bin"

// seedSplitFrozen2714 stores a manifest recording splitBig2714 split in two
// parts, each in a chunk of its own, and /src/a.txt in a third, every chunk
// in GLACIER, and returns the S3 URL of its upload. The pipeline refuses to
// split a file, so no upload writes one; this builds it. The chunks aren't
// tars of the files: no test that seeds them reads them.
func seedSplitFrozen2714(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	cfg := aws.Config{Region: testRegion, BaseEndpoint: aws.String(substrateURL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}
	s3c := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	bucket := fmt.Sprintf("split-all-2714-%d", time.Now().UnixNano())
	_, err := s3c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	require.NoError(t, err)
	dropBucketAtCleanup(t, s3c, bucket)

	const prefix, uploadID = "archive", "u-split-2714"
	body := bytes.Repeat([]byte("cargoship-test 2714 split "), 4096)
	var chunks []manifest.ChunkEntry
	for i := range 3 {
		key := fmt.Sprintf("uploads/%s/shard-0/chunk-%d.tar.zst", uploadID, i)
		_, err := s3c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(prefix + "/" + key),
			Body: bytes.NewReader(body), StorageClass: s3types.StorageClassGlacier})
		require.NoError(t, err)
		chunks = append(chunks, manifest.ChunkEntry{ID: i, S3Key: key, FileCount: 1, CompressedSize: int64(len(body))})
	}
	part := func(i int) manifest.FileEntry {
		return manifest.FileEntry{Path: splitBig2714, Size: 2048, PartIndex: i, TotalParts: 2, Offset: int64(1024 * i),
			Length: 1024, ChunkID: i, S3Key: chunks[i].S3Key}
	}
	m := &manifest.Manifest{
		Version: manifest.ManifestVersion, UploadID: uploadID, Bucket: bucket, Prefix: prefix, SourcePath: "/src",
		TotalFiles: 2, TotalChunks: len(chunks), Chunks: chunks,
		Files: []manifest.FileEntry{part(0), part(1), {Path: "/src/a.txt", Size: 64, ChunkID: 2, S3Key: chunks[2].S3Key}},
	}
	require.NoError(t, m.UploadToS3(ctx, s3c, true))
	return "s3://" + bucket + "/" + prefix + "/uploads/" + uploadID
}

// TestRestore_AllNamesASplitFileOnce pins the #2714 review, round 3.
// `restore --all` named each file entry's path, so a file split in two parts
// was named twice. It was the one selection not named once
// (DistinctTargets) before the pre-flight. Its dry run listed the file twice
// in would_fail, its pre-flight counted it twice, and the job a restore
// waiting on Glacier saved recorded it twice, while the restore restored it
// once. Each now names it once.
func TestRestore_AllNamesASplitFileOnce(t *testing.T) {
	url := seedSplitFrozen2714(t)
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	t.Run("the dry run and its pre-flight", func(t *testing.T) {
		// A file at d: the destination can't create d/big.bin, so the
		// pre-flight fails it before it requests anything for it (#2104).
		dest := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dest, "d"), []byte("a file, not a directory"), 0o600))
		c := NewRestoreCmd()
		c.SetOut(io.Discard)
		c.SetErr(io.Discard)
		c.SetArgs([]string{url, dest, "--all", "--dry-run", "--json", "--region", testRegion})
		var stdout string
		var err error
		stderr := captureStderr(t, func() { stdout = captureStdout(t, func() { err = c.Execute() }) })
		require.NoError(t, err, "%s\n%s", stdout, stderr)
		var plan struct {
			WouldFail []wouldFail `json:"would_fail"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &plan), "stdout is the JSON alone: %s", stdout)
		require.Len(t, plan.WouldFail, 1, "the split file would fail once: %s", stdout)
		assert.Equal(t, splitBig2714, plan.WouldFail[0].Path)
		assert.Contains(t, stderr, "1 file(s) would fail", "the pre-flight counts it once")
		assert.NotContains(t, stderr, "2 file(s) would fail")
	})

	t.Run("the job a restore waiting on Glacier saves", func(t *testing.T) {
		out, err := runOut(t, NewRestoreCmd(), url, t.TempDir(), "--all", "--region", testRegion)
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "restore pending")
		_, job := onlyJob(t)
		got := job.Selection.FilePaths
		slices.Sort(got)
		assert.Equal(t, []string{"/src/a.txt", splitBig2714}, got, "the job names each file once")
	})
}
