//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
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

// TestRestore_RefusesASplitFilesPart pins #3170: no upload stores a split
// file's part, as NewPipeline refuses file splitting (#1628), so a manifest
// that records one is damaged or was planted. The read refuses it, exit 1,
// naming the upload and the field, with the way on once, before anything is
// requested or saved: a dry run, and a restore that would wait on Glacier,
// which saves no job. It replaces TestRestore_AllNamesASplitFileOnce (the
// #2714 review, round 3), which pinned how `restore --all` named such a
// file, once, in its dry run, its pre-flight and its job.
func TestRestore_RefusesASplitFilesPart(t *testing.T) {
	url := seedSplitFrozen2714(t)
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	for _, args := range [][]string{{"--all", "--dry-run", "--json"}, {"--all"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), append([]string{url, dest}, append(args, "--region", testRegion)...)...)
			require.Error(t, err, out)
			said := err.Error()
			assert.Contains(t, said, "the manifest of upload u-split-2714 records files[0] with a total_parts 2, as only a "+
				"split file's part does, and no upload stores one (file splitting is refused, #1628)")
			assert.Equal(t, 1, strings.Count(said, manifest.IncompleteWayOn), "the way on once: %s", said)
			assert.NotContains(t, said, "restore pending")
			entries, rerr := os.ReadDir(dest)
			require.NoError(t, rerr)
			assert.Empty(t, entries, "nothing is written")
			store, serr := restore.NewDefaultStore()
			require.NoError(t, serr)
			jobs, lerr := store.List()
			require.NoError(t, lerr)
			assert.Empty(t, jobs, "no job is saved")
		})
	}
}
