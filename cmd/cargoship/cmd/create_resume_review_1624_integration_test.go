//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// stripPartialEncryption rewrites upload id's partial manifest under prefix
// without the encryption it records, as a CargoShip that didn't record it
// wrote one.
func (e *uploadEmulator) stripPartialEncryption(t *testing.T, prefix, id string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.NotNil(t, m.Encryption, "the partial manifest records the key to begin with")
	m.Encryption = nil
	data, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ)), Body: bytes.NewReader(data)})
	require.NoError(t, err)
}

// TestCreateUpload_ResumeReviewRound2 pins the #1624 review's second round
// for `create upload --resume`.
func TestCreateUpload_ResumeReviewRound2(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := interruptedSource(t)
	n := 0
	interrupted := func(t *testing.T, key string) (prefix, id string) {
		t.Helper()
		n++
		prefix = fmt.Sprintf("create-resume-r2-%d", n)
		id = fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.KMSKeyID = key })
		return prefix, id
	}

	// 15: a partial manifest that records no encryption says nothing of the
	// key; the local state, of the same source and destination, does.
	t.Run("a partial manifest that records no encryption", func(t *testing.T) {
		prefix, id := interrupted(t, key)
		e.stripPartialEncryption(t, prefix, id)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.NoError(t, err, out)
		chunks := e.chunkEncryption(t, prefix, id)
		require.Greater(t, len(chunks), 1)
		for k, enc := range chunks {
			assert.Equal(t, key, enc.KMSKeyID, "%s is stored %s, not under the upload's key", k, enc)
		}
	})

	// 15: and a local state that records another key than the partial
	// manifest is refused: which the upload was started with can't be told.
	t.Run("a local state that disagrees", func(t *testing.T) {
		prefix, id := interrupted(t, key)
		st, err := resume.LoadState(id)
		require.NoError(t, err)
		st.KMSKeyID = e.newKey(t)
		require.NoError(t, resume.SaveState(st))
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.Error(t, err, out)
		assert.ErrorContains(t, err, id)
		assert.ErrorContains(t, err, "resume state")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "a refused resume stores nothing")
	})

	// 17: a local state of another source, with no partial manifest, is
	// refused as the pipeline refuses another source's partial manifest.
	t.Run("a local state of another source", func(t *testing.T) {
		const prefix = "create-resume-r2-source"
		id := fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
		other, err := filepath.Abs(writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1624 other\n"}))
		require.NoError(t, err)
		require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: time.Now(), LastSave: time.Now(),
			SourceDir: other, Bucket: e.bucket, Prefix: prefix, Region: testRegion, KMSKeyID: key, Settings: &resume.UploadSettings{}}))
		t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.Error(t, err, out)
		assert.ErrorContains(t, err, "is an upload of source")
		assert.Empty(t, e.keys(t, prefix), "a refused resume stores nothing")
	})

	// 18: a HEAD of the encrypted partial manifest that S3 refuses doesn't
	// show there is none; it was taken for none, and the rest stored under
	// the bucket's default encryption.
	t.Run("an encrypted partial manifest that can't be looked for", func(t *testing.T) {
		const prefix = "create-resume-r2-denied"
		id := fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
		_, err := hasEncryptedPartial(context.Background(), fleetRoleS3(e.s3, prefix, nil), e.bucket, prefix, id)
		require.Error(t, err, "a refused HEAD doesn't show there is no encrypted partial manifest")
		assert.ErrorContains(t, err, id)
		assert.ErrorContains(t, err, "AccessDenied")
	})

	// 16: the refusal of a key from storage.kms_key_id named --kms-key-id,
	// which it wasn't passed as, and said to resume without it, which the
	// config file's key would still be.
	t.Run("storage.kms_key_id names another key", func(t *testing.T) {
		other := e.newKey(t)
		encryptionConfigHome(t, "storage:\n  kms_key_id: "+other+"\n")
		prefix, id := interrupted(t, key)
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "storage.kms_key_id")
		assert.ErrorContains(t, err, "--kms-key-id "+key+", which overrides")
		assert.NotContains(t, err.Error(), "without --kms-key-id")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "a refused resume stores nothing")
	})
}
