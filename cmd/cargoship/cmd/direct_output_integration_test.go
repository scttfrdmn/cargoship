//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dustin/go-humanize"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storedBytes returns the total size of every object under prefix.
func (e *uploadEmulator) storedBytes(t *testing.T, prefix string) int64 {
	t.Helper()
	var n int64
	p := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket), Prefix: aws.String(prefix + "/")})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			n += aws.ToInt64(o.Size)
		}
	}
	return n
}

// listStorageJSON is the storage part of the `list --json` document, as a
// script reads it.
type listStorageJSON struct {
	Direct          bool  `json:"direct"`
	StoredBytes     int64 `json:"stored_bytes"`
	CompressedBytes int64 `json:"compressed_bytes"`
}

// runListJSON runs `list URL --json` and decodes its document.
func runListJSON(t *testing.T, url string) listStorageJSON {
	t.Helper()
	var buf bytes.Buffer
	c := NewListCmd()
	c.SetArgs([]string{url, "--region", testRegion, "--json"})
	c.SetOut(&buf)
	c.SetErr(io.Discard)
	require.NoError(t, c.Execute())
	var r listStorageJSON
	require.NoError(t, json.Unmarshal(buf.Bytes(), &r), buf.String())
	return r
}

// outputTree is the two-file source both tests below upload.
func outputTree(t *testing.T) string {
	t.Helper()
	return writeSourceTree(t, map[string]string{
		"a.txt":   "cargoship-test 1310 output a\n",
		"d/b.txt": "cargoship-test 1310 output b\n",
	})
}

// TestDirectUploadOutput pins #1310: a direct upload (one object per file) got
// output shaped for a chunked one. info said "100.0% reduction", list "0 B
// compressed", the upload summary "Shards Created: 4", restore "Chunks
// downloaded", plain verify warned "No chunk checksums present (integrity
// verification unavailable)" and "Shard N has no chunks" although every file
// has its own checksum, and delete counted and listed eight manifest names and
// legacy keys that don't exist.
func TestDirectUploadOutput(t *testing.T) {
	e := newUploadEmulator(t)
	src := outputTree(t)
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/direct", "--region", testRegion, "--ignore-budget", "--direct-upload")
	require.NoError(t, err, out)
	keys := e.keys(t, "direct")
	require.Len(t, keys, 3, "two file objects and the manifest: %v", keys)
	id := uploadIDFromKeys(t, "direct", keys)
	url := "s3://" + e.bucket + "/direct/uploads/" + id

	t.Run("upload summary", func(t *testing.T) {
		assert.NotContains(t, out, "Shards Created")
		assert.Contains(t, out, "Storage:           direct (one object per file)")
		assert.Contains(t, out, "Objects Stored:    2\n")
	})

	t.Run("info", func(t *testing.T) {
		for _, args := range [][]string{{url}, {url, "--verbose"}} {
			out, err := runOut(t, NewInfoCmd(), append(args, "--region", testRegion)...)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "reduction")
			assert.NotContains(t, out, "Compressed Size")
			assert.NotContains(t, out, "Shard Distribution")
			assert.NotContains(t, out, "Shard 0:")
			assert.NotContains(t, out, "per-shard")
			assert.Contains(t, out, "Storage:          direct (one object per file)")
			assert.Contains(t, out, "Stored Size:      58 B in 2 objects (each file as it is, not compressed)")
		}
	})

	t.Run("list", func(t *testing.T) {
		out, err := runOut(t, NewListCmd(), url, "--region", testRegion)
		require.NoError(t, err, out)
		assert.NotContains(t, out, "compressed")
		assert.NotContains(t, out, "chunks")
		assert.Contains(t, out, "📊 Stats: 2 files, direct (one object per file)")
		assert.Contains(t, out, "💾 Size: 58 B, stored in 2 objects")

		out, err = runOut(t, NewListCmd(), url, "--region", testRegion, "--verbose")
		require.NoError(t, err, out)
		assert.NotContains(t, out, "Chunk:")
		assert.Contains(t, out, "S3 Key: direct/uploads/"+id+"/files/a.txt")

		r := runListJSON(t, url)
		assert.True(t, r.Direct)
		assert.EqualValues(t, 58, r.StoredBytes)
	})

	t.Run("verify", func(t *testing.T) {
		for _, mode := range []string{"--verbose", "--quick"} {
			out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, mode)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "integrity verification unavailable", mode)
			assert.NotContains(t, out, "has no chunks", mode)
			assert.NotContains(t, out, "Warnings", mode)
			assert.NotContains(t, out, "Total Shards", mode)
			assert.NotContains(t, out, "Total Chunks", mode)
			assert.Contains(t, out, "Storage:          direct (one object per file)", mode)
			assert.Contains(t, out, "Checksums:        sha256 for 2 of 2 files", mode)
			assert.Contains(t, out, "--deep to download each file's object and check it against its sha256 checksum", mode)
		}
	})

	t.Run("restore", func(t *testing.T) {
		out, err := runOut(t, NewRestoreCmd(), url, t.TempDir(), "--region", testRegion, "--all")
		require.NoError(t, err, out)
		assert.NotContains(t, out, "hunks")
		assert.Contains(t, out, "Manifest loaded: 2 files, direct (one object per file)")
		assert.Contains(t, out, "Objects downloaded: 2\n")

		out, err = runOut(t, NewRestoreCmd(), url, t.TempDir(), "--region", testRegion, "--all", "--dry-run")
		require.NoError(t, err, out)
		assert.NotContains(t, out, "hunks")
		assert.NotContains(t, out, "compressed")
		assert.Contains(t, out, "Objects:           2\n")
		assert.Contains(t, out, "Data (stored):     58 B\n")
	})

	stored := e.storedBytes(t, "direct")
	t.Run("delete --dry-run", func(t *testing.T) {
		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
		require.NoError(t, err, out)
		assert.NotContains(t, out, "Shards:")
		assert.NotContains(t, out, "Chunks:")
		assert.NotContains(t, out, "Compressed:")
		assert.Contains(t, out, "Storage:          direct (one object per file)")
		assert.Contains(t, out, fmt.Sprintf("S3 Objects:       3 objects (%s)", humanize.Bytes(uint64(stored))))
		assert.Contains(t, out, "Total: 3 S3 objects")
		assert.NotContains(t, out, "//uploads", "a legacy key that doesn't exist")
		assert.NotContains(t, out, "encrypted", "a manifest name that doesn't exist")
		for _, k := range keys {
			assert.Contains(t, out, "s3://"+e.bucket+"/"+k+"\n")
		}
	})

	t.Run("delete", func(t *testing.T) {
		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Objects deleted:  3 objects")
		assert.Contains(t, out, "Space freed:      "+humanize.Bytes(uint64(stored)))
		assert.Empty(t, e.keys(t, "direct"))
	})
}

// TestChunkedUploadOutputUnchanged is #1310's regression test for a chunked
// upload: its output keeps the shard, chunk and compression lines the direct
// fix took out of a direct upload's. Only delete changes, as for a direct
// upload: it counts the objects that exist.
func TestChunkedUploadOutputUnchanged(t *testing.T) {
	e := newUploadEmulator(t)
	src := outputTree(t)
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/chunked", "--region", testRegion, "--ignore-budget", "--direct-upload=false")
	require.NoError(t, err, out)
	keys := e.keys(t, "chunked")
	require.Len(t, keys, 2, "one chunk and the manifest: %v", keys)
	id := uploadIDFromKeys(t, "chunked", keys)
	url := "s3://" + e.bucket + "/chunked/uploads/" + id

	t.Run("upload summary", func(t *testing.T) {
		assert.Contains(t, out, "Shards Created:")
		assert.NotContains(t, out, "Objects Stored")
		assert.NotContains(t, out, "one object per file")
	})

	t.Run("info", func(t *testing.T) {
		out, err := runOut(t, NewInfoCmd(), url, "--region", testRegion, "--verbose")
		require.NoError(t, err, out)
		for _, want := range []string{"Compressed Size:", "Algorithm:        zstd", "Total Shards:", "Total Chunks:     1 (",
			"Shard 0:", "Avg Chunk Size:", "Files per Chunk:  2 files"} {
			assert.Contains(t, out, want)
		}
		assert.NotContains(t, out, "one object per file")
		assert.NotContains(t, out, "Stored Size")
	})

	t.Run("list", func(t *testing.T) {
		out, err := runOut(t, NewListCmd(), url, "--region", testRegion, "--verbose")
		require.NoError(t, err, out)
		assert.Contains(t, out, "📊 Stats: 2 files, 1 chunks, ")
		assert.Contains(t, out, "compressed (")
		assert.Contains(t, out, "Chunk: 0, Shard: 0")
		assert.NotContains(t, out, "one object per file")

		r := runListJSON(t, url)
		assert.False(t, r.Direct)
		assert.Positive(t, r.CompressedBytes)
		assert.Equal(t, r.CompressedBytes, r.StoredBytes)
	})

	t.Run("verify", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--verbose")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Total Shards:")
		assert.Contains(t, out, "Total Chunks:     1\n")
		assert.Contains(t, out, "Run with --deep to download the stored data and check it against the manifest's checksums")
		assert.NotContains(t, out, "one object per file")
		// #1329: a chunked upload's checksum line counts its chunks too.
		assert.Contains(t, out, "Checksums:        sha256 for 1 of 1 chunks (per frame), 2 of 2 files\n")
	})

	t.Run("restore", func(t *testing.T) {
		out, err := runOut(t, NewRestoreCmd(), url, t.TempDir(), "--region", testRegion, "--all")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Manifest loaded: 2 files, 1 chunks")
		assert.Contains(t, out, "Chunks downloaded: 1\n")
		assert.NotContains(t, out, "Objects downloaded")

		out, err = runOut(t, NewRestoreCmd(), url, t.TempDir(), "--region", testRegion, "--all", "--dry-run")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Chunks:            1\n")
		assert.Contains(t, out, "Data (compressed):")
	})

	t.Run("delete counts the objects that exist", func(t *testing.T) {
		stored := e.storedBytes(t, "chunked")
		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Shards:")
		assert.Contains(t, out, "Chunks:           1 chunks")
		assert.Contains(t, out, "Compressed:")
		assert.Contains(t, out, fmt.Sprintf("S3 Objects:       2 objects (%s)", humanize.Bytes(uint64(stored))))
		assert.Contains(t, out, "Total: 2 S3 objects")
		assert.NotContains(t, out, "//uploads")

		out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Objects deleted:  2 objects")
		assert.Contains(t, out, "Space freed:      "+humanize.Bytes(uint64(stored)))
		assert.Empty(t, e.keys(t, "chunked"))
	})
}

// TestDelete_SaysWhatIsAlreadyGone: delete counts the objects that exist
// (#1310), and says how many of the manifest's data objects are not in S3.
func TestDelete_SaysWhatIsAlreadyGone(t *testing.T) {
	e := newUploadEmulator(t)
	out, err := runOut(t, NewUploadCmd(), outputTree(t), "s3://"+e.bucket+"/gone", "--region", testRegion, "--ignore-budget", "--direct-upload")
	require.NoError(t, err, out)
	id := uploadIDFromKeys(t, "gone", e.keys(t, "gone"))
	_, err = e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String("gone/uploads/" + id + "/files/a.txt")})
	require.NoError(t, err)

	out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/gone/uploads/"+id, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.Contains(t, out, "S3 Objects:       2 objects")
	assert.Contains(t, out, "Already gone:     1 data object(s) the manifest names are not in S3")
	assert.Contains(t, out, "Objects deleted:  2 objects")
	assert.Empty(t, e.keys(t, "gone"))
}
