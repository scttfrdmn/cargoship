//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_ALostWritesReadBackThatRecordsAnotherBucketIsStoredHere pins
// the #2096 review's L2. Balance B of an upload a release before v0.44.0
// stored at "<prefix>//uploads/" (#1012) stores its manifest, and the
// response is lost; read back, the manifest is one another command built on
// B's, which records another bucket. Once B removes the legacy copy, it
// stores that read-back again (on a store that keeps both keys' bodies in
// one file, bodyFoldingStore, #2715, the normalized key no longer reads
// back), and the write went to
// the bucket the read-back records: a plain write there before #2090, and a
// write #2090 refuses, as its condition, on this bucket, can't apply. The
// upload was left with no manifest, and the error said a pre-#1012 copy
// couldn't be removed. Now the read-back is stored here, where it was read.
func TestBalance_ALostWritesReadBackThatRecordsAnotherBucketIsStoredHere(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "legacy-lost-readback-2090"
	want, ids, _ := legacyChain(t, e, prefix, 1)
	kept := ids[0]
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	fold := &bodyFoldingStore{next: http.DefaultTransport}
	f := &balanceFaults{next: fold, manifestKey: key, loseManifest: true}
	f.afterLostManifest = func() {
		f.loseManifest = false // only B's own write is lost
		// Another command builds on B's manifest, and stores one that
		// records another bucket.
		e.moveFilesOutOfANewChunk(t, prefix, kept)
		m := e.manifestOf(t, prefix, kept)
		m.Bucket = e.bucket + "-recorded"
		body, err := m.ToJSONCompressed()
		require.NoError(t, err)
		_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: bytes.NewReader(body), ContentEncoding: aws.String("gzip")})
		require.NoError(t, err)
	}

	out, err := e.rebalanceWith(t, context.Background(), f, prefix, kept, 1)
	require.True(t, fold.folded.Load(), "the manifest's read-back found its body gone with the legacy copy's: %v\n%s", err, out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "another command has changed it since")
	got := e.manifestOf(t, prefix, kept)
	assert.Equal(t, e.bucket, got.Bucket, "the read-back is stored again here, and records this bucket")
	assert.True(t, slices.ContainsFunc(got.Chunks, func(c manifest.ChunkEntry) bool {
		return strings.Contains(c.S3Key, "/chunk-rebalance-1852")
	}), "the manifest stored again is the read-back, the other command's")
	e.requireChunksStored(t, prefix, kept)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
