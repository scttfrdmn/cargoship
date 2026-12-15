//go:build integration

package cmd

import (
	"context"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestWriters_EachSealingWriterJudgesTheVersionItWouldSealOverAPlaintextHead
// is the #2363 review's fourth round, its third nit. Only sync's wiring of
// parentCheck.seals was pinned: `upload --incremental`, the resumes'
// judgement of the version they build on (judgeResumedVersion, which
// `cargoship resume` and `upload`/`sync --resume` reach through
// resumeGuards), and the fleet cycle set it too, untested. Each refuses to
// seal under K2 over a plaintext dataset whose data is under K1, naming K1,
// and builds as a plaintext writer under K2.
func TestWriters_EachSealingWriterJudgesTheVersionItWouldSealOverAPlaintextHead(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	k1, k2 := e.newKey(t), e.newKey(t)
	assertRefused := func(t *testing.T, err error, way string) {
		t.Helper()
		require.Error(t, err, "a version sealed under K2 over data under K1 is one every read refuses")
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "is stored under KMS key "+k1)
		assert.Contains(t, err.Error(), way)
	}
	byFlag := "--trust-manifest-key " + k1
	// #2430 review: an agent run with a config (runOneSync's default) lists
	// its trusted keys in the config.
	byConfig := "list " + k1 + " in the config's trust_manifest_keys"

	t.Run("upload --incremental", func(t *testing.T) {
		const prefix = "seals-upload"
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test review4 upload a\n"})
		_, err := e.upload(t, src, prefix, "--kms-key-id", k1)
		require.NoError(t, err)
		v1 := e.newUploadID(t, prefix)
		prev := e.prevManifestFile(t, prefix, v1)
		touchFile(t, src, "b.txt", "cargoship-test review4 upload b\n", time.Now().Add(-time.Hour))
		out, err := e.upload(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--incremental", "--prev-manifest", prev)
		assertRefused(t, err, byFlag)
		assert.Empty(t, encryptedVersions(t, e, prefix), "nothing is stored:\n%s", out)
		out, err = e.upload(t, src, prefix, "--kms-key-id", k2, "--incremental", "--prev-manifest", prev)
		require.NoError(t, err, "a plaintext version under K2 is judged by how it is stored:\n%s", out)
	})

	t.Run("cargoship resume", func(t *testing.T) {
		const prefix = "seals-resume"
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test review4 resume a\n"})
		abs, err := filepath.Abs(src)
		require.NoError(t, err)
		require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
		v1 := e.newUploadID(t, prefix)
		touchFile(t, src, "b.txt", "cargoship-test review4 resume b\n", time.Now().Add(-time.Hour))
		state := func(seals bool) *resume.UploadState {
			return &resume.UploadState{UploadID: "20261215-0123456789abcdee", Bucket: e.bucket, Prefix: prefix, KMSKeyID: k2,
				EncryptManifest: seals, SourceDir: abs, Settings: &resume.UploadSettings{PreviousUploadID: v1}}
		}
		way := incrementalWay{resumed: "20261215-0123456789abcdee", by: resumeByCommand}

		_, err = judgeResumedVersion(ctx, io.Discard, e.s3, e.kms, state(true), way, prevFile{})
		assertRefused(t, err, byFlag)
		judged, err := judgeResumedVersion(ctx, io.Discard, e.s3, e.kms, state(false), way, prevFile{})
		require.NoError(t, err)
		require.NotNil(t, judged.m)
	})

	t.Run("a fleet cycle", func(t *testing.T) {
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test review4 fleet a\n"})
		abs, err := filepath.Abs(src)
		require.NoError(t, err)
		p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w2363r4", sourcePath: abs,
			region: testRegion, writerID: "w2363r4", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
			trackDeletes: true, enc: syncEncryption{kmsKeyID: k1, kmsClient: e.kms}}
		_, err = runOneSync(ctx, p)
		require.NoError(t, err)
		touchFile(t, src, "b.txt", "cargoship-test review4 fleet b\n", time.Now().Add(-time.Hour))

		p.enc = syncEncryption{kmsKeyID: k2, encryptManifest: true, kmsClient: e.kms}
		res, err := runOneSync(ctx, p)
		assertRefused(t, err, byConfig)
		var ss fleet.SourceStatus
		recordCycleFailure(&ss, res, err)
		assert.False(t, ss.OK)
		assert.Contains(t, ss.LastError, "is stored under KMS key "+k1, "the heartbeat's error says so")
		assert.Empty(t, encryptedVersions(t, e, p.prefix), "nothing is stored")

		p.trustKeys = []string{k1}
		_, err = runOneSync(ctx, p)
		require.NoError(t, err, "trusted, it builds")
		assert.Len(t, encryptedVersions(t, e, p.prefix), 1)
	})
}
