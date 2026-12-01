//go:build integration

package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// uploadChunked uploads the two-file tree under prefix, packed into chunks,
// and returns its manifest and URL.
func (e *uploadEmulator) uploadChunked(t *testing.T, prefix string) (*manifest.Manifest, string) {
	t.Helper()
	out, err := runOut(t, NewUploadCmd(), outputTree(t), "s3://"+e.bucket+"/"+prefix,
		"--region", testRegion, "--ignore-budget", "--direct-upload=false")
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	return ms[0], "s3://" + e.bucket + "/" + prefix + "/uploads/" + ms[0].UploadID
}

// TestVerify_FreshChunkedUploadHasNoIntegrityWarnings pins #1329: plain
// verify on a chunked upload warned "No chunk checksums present (integrity
// verification unavailable)", because since #522 a framed chunk records a
// checksum per frame and no whole-object one, and "Shard N has no chunks"
// because the upload had fewer chunks than shards. verify --deep checks the
// frame checksums, and an empty shard is normal.
func TestVerify_FreshChunkedUploadHasNoIntegrityWarnings(t *testing.T) {
	e := newUploadEmulator(t)
	m, url := e.uploadChunked(t, "framed")
	require.Len(t, m.Chunks, 1)
	require.Less(t, m.TotalChunks, m.ShardCount, "the test needs fewer chunks than shards")
	require.NotEmpty(t, m.Chunks[0].Frames, "the test needs a framed chunk")
	require.Empty(t, m.Chunks[0].Checksum, "a framed chunk records no whole-object checksum (#522)")

	for _, mode := range []string{"--verbose", "--quick"} {
		out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, mode)
		require.NoError(t, err, out)
		assert.Contains(t, out, "✅ Validation: PASS", mode)
		assert.NotContains(t, out, "Warnings", mode)
		assert.NotContains(t, out, "integrity verification unavailable", mode)
		assert.NotContains(t, out, "has no chunks", mode)
		assert.Contains(t, out, "Checksums:        sha256 for 1 of 1 chunks (per frame), 2 of 2 files\n", mode)
		assert.Contains(t, out, "Run with --deep to download the stored data and check it against the manifest's checksums", mode)
	}

	out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS", "the checksums plain verify reports are the ones --deep checks")
}

// TestVerify_ManifestWithoutChecksumsStillWarns: a chunked manifest that truly
// records no checksums (one written before checksum capture) still warns that
// verify --deep has nothing to check the data against (#1329).
func TestVerify_ManifestWithoutChecksumsStillWarns(t *testing.T) {
	e := newUploadEmulator(t)
	m, url := e.uploadChunked(t, "bare")
	for i := range m.Chunks {
		m.Chunks[i].Checksum, m.Chunks[i].Frames = "", nil
	}
	for i := range m.Files {
		m.Files[i].Checksum = ""
	}
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))

	out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--verbose")
	require.NoError(t, err, out)
	assert.Contains(t, out, "⚠️  Warnings: 2")
	assert.Contains(t, out, "No file checksums present (integrity verification unavailable)")
	assert.Contains(t, out, "No chunk checksums present (integrity verification unavailable)")
	assert.Contains(t, out, "Checksums:        none recorded, so verify --deep can't check the data\n")
	assert.NotContains(t, out, "has no chunks")
}
