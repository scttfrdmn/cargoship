//go:build integration

package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestResume_ReviewRound3RequireEncryption pins the #1624 review's third
// round for security.require_encryption and the key a resume takes.
func TestResume_ReviewRound3RequireEncryption(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := interruptedSource(t)
	n := 0
	interrupted := func(t *testing.T, key string) (prefix, id string) {
		t.Helper()
		n++
		prefix = fmt.Sprintf("resume-r3-%d-%d", time.Now().UnixNano(), n)
		id = fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.KMSKeyID = key })
		return prefix, id
	}
	const required = "security:\n  require_encryption: true\n"

	// 8: create upload --resume of an upload started without a key was told
	// to pass --kms-key-id or set storage.kms_key_id, which the resume then
	// refuses: it can't take a key the upload didn't start with.
	t.Run("create upload, an upload started without a key", func(t *testing.T) {
		encryptionConfigHome(t, required)
		prefix, id := interrupted(t, "")
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, id)
		assert.ErrorContains(t, err, "started without a KMS key")
		assert.ErrorContains(t, err, "without --resume")
		assert.NotContains(t, err.Error(), "pass --kms-key-id or set storage.kms_key_id")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "a refused resume stores nothing")
	})

	// 9: a --kms-key-id other than the upload's key was told to resume
	// without --kms-key-id to take the upload's, which takes
	// storage.kms_key_id's, a third key, instead.
	t.Run("upload, another key with a third in storage.kms_key_id", func(t *testing.T) {
		third := e.newKey(t)
		encryptionConfigHome(t, "storage:\n  kms_key_id: "+third+"\n")
		prefix, id := interrupted(t, key)
		before := e.keys(t, prefix)
		out, err := e.upload(t, src, prefix, "--resume", "--kms-key-id", e.newKey(t))
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, id)
		assert.ErrorContains(t, err, "--kms-key-id "+key)
		assert.NotContains(t, err.Error(), "without --kms-key-id to take it", "that takes storage.kms_key_id's key")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "a refused resume stores nothing")
	})

	// 10: upload --resume checked require_encryption against --kms-key-id and
	// storage.kms_key_id before it found the upload, so one started with a
	// key, resumed without the flag, was refused; create upload checks the
	// key the resume takes.
	t.Run("upload, an upload started with a key, resumed without the flag", func(t *testing.T) {
		encryptionConfigHome(t, required)
		prefix, id := interrupted(t, key)
		out, err := e.upload(t, src, prefix, "--resume")
		require.NoError(t, err, out)
		_, err = manifest.DownloadFromS3(t.Context(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err, "the upload is resumed and completed")
		for k, enc := range e.chunkEncryption(t, prefix, id) {
			assert.Equal(t, key, enc.KMSKeyID, "%s is stored %s, not under the upload's key", k, enc)
		}
	})
	t.Run("upload, an upload started without a key", func(t *testing.T) {
		encryptionConfigHome(t, required)
		prefix, id := interrupted(t, "")
		before := e.keys(t, prefix)
		out, err := e.upload(t, src, prefix, "--resume")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, id)
		assert.ErrorContains(t, err, "started without a KMS key")
		assert.ErrorContains(t, err, "--force-restart")
		assert.NotContains(t, err.Error(), "pass --kms-key-id or set storage.kms_key_id")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "a refused resume stores nothing")
	})
}
