//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// chunkEncryption returns how each chunk object of upload id under prefix is
// stored, by key.
func (e *uploadEmulator) chunkEncryption(t *testing.T, prefix, id string) map[string]manifest.ObjectEncryption {
	t.Helper()
	out := map[string]manifest.ObjectEncryption{}
	for _, k := range e.keys(t, prefix) {
		if !strings.Contains(k, "/uploads/"+id+"/shard-") {
			continue
		}
		h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		out[k] = manifest.ObjectEncryption{Algorithm: string(h.ServerSideEncryption), KMSKeyID: aws.ToString(h.SSEKMSKeyId)}
	}
	return out
}

// TestCreateUpload_ResumeKeepsTheUploadsKMSKey pins #1624: `create upload
// --resume` without the --kms-key-id the upload was started with stored the
// rest of its chunks without the key (SSE-S3), while the final manifest still
// recorded the key. `upload --resume` refuses that (#1527); create upload
// now applies the same rules to what the upload's partial manifest records:
// an unset key is the upload's own, and another key, an explicit empty one,
// or a key added to an upload started without one is a usage error that
// stores nothing.
func TestCreateUpload_ResumeKeepsTheUploadsKMSKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := interruptedSource(t)
	n := 0
	interrupted := func(t *testing.T, key string) (prefix, id string) {
		t.Helper()
		n++
		prefix = fmt.Sprintf("create-resume-kms-%d", n)
		id = fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.KMSKeyID = key })
		return prefix, id
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"with --upload-id", []string{"--resume", "--upload-id"}},
		{"auto-detected", []string{"--resume"}},
	} {
		t.Run("the upload's key, "+tc.name, func(t *testing.T) {
			prefix, id := interrupted(t, key)
			args := append([]string{src, "--prefix", prefix}, tc.args...)
			if tc.args[len(tc.args)-1] == "--upload-id" {
				args = append(args, id)
			}
			out, err := e.createUpload(t, args...)
			require.NoError(t, err, out)

			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			require.Len(t, m.Files, interruptedFiles)
			require.NotNil(t, m.Encryption)
			assert.Equal(t, key, m.Encryption.DataKMSKeyID)
			chunks := e.chunkEncryption(t, prefix, id)
			require.Greater(t, len(chunks), 1, "the resume stored chunks of its own")
			for k, enc := range chunks {
				assert.True(t, enc.KMS(), "%s is stored %s, not under the upload's key", k, enc)
				assert.Equal(t, key, enc.KMSKeyID, k)
			}
		})
	}

	t.Run("another key, or none", func(t *testing.T) {
		other := e.newKey(t)
		for _, keyArgs := range [][]string{{"--kms-key-id", other}, {"--kms-key-id", ""}} {
			prefix, id := interrupted(t, key)
			before := e.keys(t, prefix)
			out, err := e.createUpload(t, append([]string{src, "--prefix", prefix, "--resume", "--upload-id", id}, keyArgs...)...)
			require.Error(t, err, "%v\n%s", keyArgs, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", keyArgs, err)
			assert.ErrorContains(t, err, "without --resume")
			if keyArgs[1] != "" {
				// #1624 review: an alias or another form of the same key is
				// compared as written, so the refusal says so.
				assert.ErrorContains(t, err, "written as it was", "%v", keyArgs)
			}
			assert.ElementsMatch(t, before, e.keys(t, prefix), "%v: a refused resume stores nothing", keyArgs)
		}
	})

	// #1624 review: a local state that can't be read isn't "no state". It
	// skipped the check, and the rest was stored under SSE-S3.
	t.Run("a local state that can't be read", func(t *testing.T) {
		const prefix = "create-resume-kms-corrupt"
		id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
		dir, err := resume.GetStateDir()
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, id+resume.StateFileExtension), []byte("{cargoship-test corrupt"), 0o600))
		t.Cleanup(func() { _ = os.Remove(filepath.Join(dir, id+resume.StateFileExtension)) })

		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.Error(t, err, out)
		assert.ErrorContains(t, err, id)
		assert.Empty(t, e.keys(t, prefix), "nothing is stored")
	})

	// #1624 review: from another host only the encrypted partial manifest is
	// there. That exited 1 with advice create upload can't follow.
	t.Run("an --encrypt-manifest upload, from another host", func(t *testing.T) {
		const prefix = "create-resume-kms-encrypted"
		id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
			cfg.KMSKeyID, cfg.EncryptManifest, cfg.KMSClient = key, true, e.kms
		})
		require.NoError(t, resume.DeleteState(id), "another host has no local state")
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "cargoship resume "+id)
		assert.ElementsMatch(t, before, e.keys(t, prefix))
	})

	// #1624 review: a resume of another source's upload is refused for that
	// (#1435), not for its key, which was checked first.
	t.Run("another source's upload", func(t *testing.T) {
		prefix, id := interrupted(t, key)
		other := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1624 other\n"})
		out, err := e.createUpload(t, other, "--prefix", prefix, "--resume", "--upload-id", id, "--kms-key-id", e.newKey(t))
		require.Error(t, err, out)
		assert.ErrorContains(t, err, "is an upload of source")
		assert.NotContains(t, err.Error(), "--kms-key-id")
	})

	// #1624 review: security.require_encryption was checked on the flag's and
	// the config file's key, before the resume took the upload's.
	t.Run("require_encryption, and the upload's key", func(t *testing.T) {
		encryptionConfigHome(t, "security:\n  require_encryption: true\n")
		prefix, id := interrupted(t, key)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.NoError(t, err, out)
		for k, enc := range e.chunkEncryption(t, prefix, id) {
			assert.Equal(t, key, enc.KMSKeyID, k)
		}
	})

	// #1624 review: one upload's ID and encryption would apply to every
	// directory. Refused since #1017, before any of this; pinned here.
	t.Run("--resume with two directories", func(t *testing.T) {
		const prefix = "create-resume-kms-two"
		second := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1624 second\n"})
		out, err := e.createUpload(t, src, second, "--prefix", prefix, "--resume", "--upload-id", "20261205-0000000000001624")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Empty(t, e.keys(t, prefix))
	})

	t.Run("interrupted before its first save", func(t *testing.T) {
		// No partial manifest: the local state records the key.
		const prefix = "create-resume-kms-state"
		id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
		abs, err := filepath.Abs(src)
		require.NoError(t, err)
		require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: time.Now(), LastSave: time.Now(),
			SourceDir: abs, Bucket: e.bucket, Prefix: prefix, Region: testRegion, KMSKeyID: key}))
		t.Cleanup(func() { _ = resume.DeleteState(id) })

		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--kms-key-id", e.newKey(t))
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Empty(t, e.keys(t, prefix), "a refused resume stores nothing")

		out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.NoError(t, err, out)
		chunks := e.chunkEncryption(t, prefix, id)
		require.NotEmpty(t, chunks)
		for k, enc := range chunks {
			assert.Equal(t, key, enc.KMSKeyID, "%s is stored %s, not under the upload's key", k, enc)
		}
	})

	t.Run("a key added to an upload started without one", func(t *testing.T) {
		prefix, id := interrupted(t, "")
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--kms-key-id", key)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ElementsMatch(t, before, e.keys(t, prefix), "a refused resume stores nothing")
	})
}
