//go:build integration

package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keyedChunked2614 uploads n files of size random bytes under name, packed
// into chunks over 4 shards, with --kms-key-id key, and returns the upload's
// manifest. Its manifest and chunks are stored under key.
func (e *uploadEmulator) keyedChunked2614(t *testing.T, name, key string, n, size int) *manifest.Manifest {
	t.Helper()
	src := t.TempDir()
	for i := range n {
		buf := make([]byte, size)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.dat", i)), buf, 0o600))
	}
	out, err := e.upload(t, src, name, "--direct-upload=false", "--shard-count", "4", "--kms-key-id", key)
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, name)
	require.Len(t, ms, 1)
	return ms[0]
}

// storeOutsideKMS2614 stores m in place of its upload's manifest, as anyone
// who may PutObject in the bucket can: with no SSE requested, so not under
// the KMS key of its data.
func (e *uploadEmulator) storeOutsideKMS2614(t *testing.T, m *manifest.Manifest) {
	t.Helper()
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
}

// TestBalance_RefusesAPlantedManifest pins #2614 for balance --execute: it
// read the manifest without the trust guard every reader judges it by, and
// refused an encrypted upload only by what the manifest's content records
// (#903). A manifest of an upload under a KMS key, stored again by anyone
// who may PutObject with its encryption left out, was balanced: its chunks
// were read, rewritten outside KMS, the plant stored, and the chunks it
// vacated, under the key, deleted. Balance now judges the version's chain
// as a read does, before it plans anything, and refuses it, exit 1, with
// nothing changed; a dry run shows its plan and says so.
func TestBalance_RefusesAPlantedManifest(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	const prefix = "balance2614"
	m := e.keyedChunked2614(t, prefix, key, 12, 2048)
	planted := *m
	planted.Encryption = nil
	e.storeOutsideKMS2614(t, &planted)
	before := e.keys(t, prefix)

	out, err := e.balance(t, prefix, m.UploadID, nil, "--execute", "--yes", "--threshold", "1.01")
	t.Log(out)
	require.Error(t, err, "balance --execute must refuse the plant:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.Equal(t, 1, ExitCode(err))
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is written or deleted")
	for _, c := range m.Chunks {
		head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key))})
		require.NoError(t, err)
		assert.Equal(t, key, aws.ToString(head.SSEKMSKeyId), "chunk %s is still under the key", c.S3Key)
	}

	t.Run("a dry run shows its plan and says it would be refused", func(t *testing.T) {
		out, err := e.balance(t, prefix, m.UploadID, nil, "--dry-run", "--threshold", "1.01")
		t.Log(out)
		require.Error(t, err, out)
		assert.Contains(t, out, "Dry Run Results")
		assert.Contains(t, out, "would be REFUSED")
		assert.Contains(t, out, "not trusted")
		assert.ElementsMatch(t, before, e.keys(t, prefix))
	})
	t.Run("--repair --execute", func(t *testing.T) {
		out, err := e.balance(t, prefix, m.UploadID, nil, "--repair", "--execute")
		t.Log(out)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.ElementsMatch(t, before, e.keys(t, prefix))
	})
	t.Run("--trust-plaintext-manifest takes it as genuine, for reading only", func(t *testing.T) {
		// The #2641 review, 9: balance doesn't write on that word over data
		// under a KMS key (TestBalance_TrustDoesNotRewriteDataUnderAKey).
		out, err := e.balance(t, prefix, m.UploadID, nil, "--dry-run", "--threshold", "1.01",
			"--trust-plaintext-manifest")
		t.Log(out)
		require.Error(t, err, out)
		assert.Contains(t, out, "trusted on request")
		assert.Contains(t, out, "as genuine for reading only")
	})
	t.Run("the flag applies only where balance judges the chain", func(t *testing.T) {
		out, err := e.balance(t, prefix, m.UploadID, nil, "--trust-plaintext-manifest")
		require.Error(t, err, out)
		assert.Equal(t, 2, ExitCode(err))
	})
}

// TestBalance_StillRefusesAGenuineKeyedUploadAsBefore pins what #2614 must
// keep: a genuine upload under a KMS key passes the guard, and is refused
// as before, as balance can't store its chunks under its key (#903).
func TestBalance_StillRefusesAGenuineKeyedUploadAsBefore(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "balance2614genuine"
	m := e.keyedChunked2614(t, prefix, key, 12, 2048)
	out, err := e.balance(t, prefix, m.UploadID, nil, "--execute", "--yes", "--threshold", "1.01")
	t.Log(out)
	require.Error(t, err, out)
	assert.NotErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.Contains(t, err.Error(), "rebalancing an encrypted upload is not supported")
}

// manifestSSE2614 returns how upload id's manifest object is stored: its
// SSE algorithm, and its KMS key.
func (e *uploadEmulator) manifestSSE2614(t *testing.T, prefix, id string) (algorithm, key string) {
	t.Helper()
	h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	return string(h.ServerSideEncryption), aws.ToString(h.SSEKMSKeyId)
}

// TestBalanceRepair_RefusesAPlantedManifest pins #2614 for balance --repair
// --execute, which runs before balance's refusal of an upload under a KMS
// key (#903). It read the manifest without the trust guard, and stored the
// repair under the key the manifest's content records. A manifest stored
// again by anyone who may PutObject, outside KMS, recording the upload's
// key, and naming one file in a chunk named as a balance names one, was
// marked checked and stored again under the upload's key with the
// operator's credentials, so every reader trusted it after. It is refused,
// exit 1, with nothing stored; a dry run says it would be.
func TestBalanceRepair_RefusesAPlantedManifest(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "repair2614"
	m := e.keyedChunked2614(t, prefix, key, 12, 2048)
	planted := *m
	planted.Files = append([]manifest.FileEntry(nil), m.Files...)
	rebalanced := "uploads/" + m.UploadID + "/shard-1/chunk-rebalance-9.tar.zst"
	_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
		CopySource: aws.String(e.bucket + "/" + manifest.ResolveObjectKey(m.Prefix, m.Bucket, planted.Files[0].S3Key)),
		Key:        aws.String(prefix + "/" + rebalanced)})
	require.NoError(t, err)
	planted.Files[0].S3Key = rebalanced
	e.storeOutsideKMS2614(t, &planted)
	stored := e.manifestBody(t, prefix, m.UploadID)

	out, err := e.balance(t, prefix, m.UploadID, nil, "--repair", "--execute")
	t.Log(out)
	alg, under := e.manifestSSE2614(t, prefix, m.UploadID)
	assert.NotEqual(t, "aws:kms", alg, "the plant isn't stored again under the upload's key (%s)", under)
	require.Error(t, err, "balance --repair --execute must refuse the plant:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.NotContains(t, out, "Storing the repaired manifest")
	assert.Equal(t, stored, e.manifestBody(t, prefix, m.UploadID), "nothing is stored")

	out, err = e.balance(t, prefix, m.UploadID, nil, "--repair")
	t.Log(out)
	require.Error(t, err, out)
	assert.Contains(t, out, "would be REFUSED")
	assert.Equal(t, stored, e.manifestBody(t, prefix, m.UploadID), "a dry run stores nothing")
}
