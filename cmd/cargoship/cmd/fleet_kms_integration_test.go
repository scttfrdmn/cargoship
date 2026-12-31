//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// assertAllSSEKMS checks that every object under prefix/uploads/ is stored
// SSE-KMS under key, and returns the keys it checked.
func assertAllSSEKMS(t *testing.T, e *uploadEmulator, prefix, key string) []string {
	t.Helper()
	var checked []string
	for _, k := range e.keys(t, prefix) {
		if !strings.HasPrefix(k, prefix+"/uploads/") {
			continue // the ghostship heartbeat lives beside the uploads
		}
		h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		assert.Equal(t, types.ServerSideEncryptionAwsKms, h.ServerSideEncryption, "%s must be SSE-KMS", k)
		assert.Equal(t, key, aws.ToString(h.SSEKMSKeyId), "%s must be under the configured key", k)
		checked = append(checked, k)
	}
	require.NotEmpty(t, checked, "nothing was uploaded under %s", prefix)
	return checked
}

// encryptedManifestIDs returns the upload IDs under prefix that have an
// encrypted final manifest, and fails if any upload has a plaintext one.
func encryptedManifestIDs(t *testing.T, keys []string, prefix string) []string {
	t.Helper()
	var ids []string
	for _, k := range keys {
		id, name, ok := manifest.UploadIDFromKey(prefix+"/uploads/", k)
		if !ok {
			continue
		}
		assert.NotEqual(t, manifest.ManifestFileNameGZ, name, "%s: a plaintext manifest was written", k)
		if name == manifest.EncryptedManifestFileNameGZ {
			ids = append(ids, id)
		}
	}
	return ids
}

// TestSync_KMSKeyEncryptsData pins #990: sync had no KMS parameter, so every
// sync backup was stored under the bucket's default encryption only.
func TestSync_KMSKeyEncryptsData(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "dir/b.txt": "cargoship-test b\n"})
	const prefix = "sync-kms"

	require.NoError(t, runSyncCmd(t, e, src, prefix, "--kms-key-id", key))
	assertAllSSEKMS(t, e, prefix, key)
}

// TestSync_EncryptManifestChainsIncrementally: under --encrypt-manifest the
// manifest is envelope-encrypted, and the next sync still finds it, so the
// second run uploads only the new file and extends the chain.
func TestSync_EncryptManifestChainsIncrementally(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"secret-name.txt": "cargoship-test a\n"})
	const prefix = "sync-encman"

	require.NoError(t, runSyncCmd(t, e, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	ids := encryptedManifestIDs(t, assertAllSSEKMS(t, e, prefix, key), prefix)
	require.Len(t, ids, 1, "one encrypted manifest after the first sync")
	first := ids[0]

	require.NoError(t, os.WriteFile(filepath.Join(src, "second-name.txt"), []byte("cargoship-test b\n"), 0o600))
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	keys := assertAllSSEKMS(t, e, prefix, key)
	for _, k := range keys {
		assert.NotContains(t, k, "secret-name", "%s reveals a file name", k)
		assert.NotContains(t, k, "second-name", "%s reveals a file name", k)
	}
	ids = encryptedManifestIDs(t, keys, prefix)
	require.Len(t, ids, 2, "the second sync records a second version")
	second := ids[0]
	if second == first {
		second = ids[1]
	}
	m, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, prefix, second)
	require.NoError(t, err)
	assert.Equal(t, first, m.PreviousManifestID, "the second sync must extend the encrypted chain")
	assert.Equal(t, manifest.SyncTypeIncremental, m.SyncType)
	require.Len(t, m.Files, 1, "only the new file is uploaded")
	assert.Equal(t, "second-name.txt", filepath.Base(m.Files[0].Path))
}

// TestSync_RefusesToDropEncryption: a sync without the key, onto a dataset
// stored under one, would write the next version under the bucket default.
func TestSync_RefusesToDropEncryption(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	const prefix = "sync-downgrade"

	require.NoError(t, runSyncCmd(t, e, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	require.NoError(t, os.WriteFile(filepath.Join(src, "b.txt"), []byte("cargoship-test b\n"), 0o600))

	err := runSyncCmd(t, e, src, prefix)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--kms-key-id")
	err = runSyncCmd(t, e, src, prefix, "--kms-key-id", key)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--encrypt-manifest")
}

// TestGhostshipRun_ConfigKMSKeyEncryptsData pins #990 for the fleet: the signed
// config's s3_config.kms_key_id and s3_config.storage_class were validated and
// never applied, so a ghostship cycle stored data under the bucket default
// encryption and the flag's storage class.
func TestGhostshipRun_ConfigKMSKeyEncryptsData(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"secret-name.txt": "cargoship-test a\n", "dir/b.txt": "cargoship-test b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	cfgPath := filepath.Join(t.TempDir(), "box.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(floored(fmt.Sprintf(`id: box
writer_id: w-kms
version: 1
encrypt_manifest: true
s3_config:
  bucket: %s
  kms_key_id: %s
  storage_class: STANDARD_IA
watch_paths:
  - path: %s
`, e.bucket, key, abs))), 0o600))

	var out bytes.Buffer
	c := NewGhostshipCmd()
	c.SetArgs([]string{"run", "--config", cfgPath, "--once", "--ignore-budget", "--region", testRegion,
		"--manifest-cache-dir", t.TempDir()})
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	require.NoError(t, c.Execute(), out.String())

	const prefix = "writers/w-kms"
	keys := assertAllSSEKMS(t, e, prefix, key)
	ids := encryptedManifestIDs(t, keys, prefix)
	require.Len(t, ids, 1, "encrypt_manifest must write an encrypted manifest")
	m, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, prefix, ids[0])
	require.NoError(t, err)
	assert.Len(t, m.Files, 2)
	require.NotEmpty(t, m.Chunks)
	for _, k := range keys {
		assert.NotContains(t, k, "secret-name", "%s reveals a file name", k)
	}
	for _, c := range m.Chunks {
		h, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(prefix + "/" + c.S3Key)})
		require.NoError(t, err, c.S3Key)
		assert.Equal(t, types.StorageClassStandardIa, h.StorageClass, "%s: s3_config.storage_class must apply", c.S3Key)
	}
}

// TestRunOneSync_DeletionOnlyVersionKeepsEncryption: the deletion-only version
// (#1018) is written outside the pipeline, so it needs the encryption too.
func TestRunOneSync_DeletionOnlyVersionKeepsEncryption(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin", trackDeletes: true,
		enc: syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: e.kms}}

	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.NotNil(t, res.Result)

	ids := encryptedManifestIDs(t, assertAllSSEKMS(t, e, p.prefix, key), p.prefix)
	require.Len(t, ids, 2, "the deletion-only version must be an encrypted manifest too")
	m, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, p.prefix, res.Result.UploadID)
	require.NoError(t, err)
	require.Len(t, m.DeletedPaths, 1)
	assert.Equal(t, "b.txt", filepath.Base(m.DeletedPaths[0]))
	assert.NotEmpty(t, m.PreviousManifestID, "it must extend the encrypted chain")
}

// TestGhostshipRun_HeartbeatUsesFleetKMSKey pins #1212: after #990 a cycle stored
// data and manifests SSE-KMS under the fleet key, but the writer's heartbeat
// (writers/<id>/status.json) was still written under the bucket default.
func TestGhostshipRun_HeartbeatUsesFleetKMSKey(t *testing.T) {
	e := newUploadEmulator(t) // skips when substrateURL == "" (KMS needs the emulator)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	cfgPath := filepath.Join(t.TempDir(), "box.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(floored(fmt.Sprintf(`id: box
writer_id: w-hb
version: 1
s3_config:
  bucket: %s
  kms_key_id: %s
watch_paths:
  - path: %s
`, e.bucket, key, abs))), 0o600))

	var out bytes.Buffer
	c := NewGhostshipCmd()
	c.SetArgs([]string{"run", "--config", cfgPath, "--once", "--ignore-budget", "--region", testRegion,
		"--manifest-cache-dir", t.TempDir()})
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	require.NoError(t, c.Execute(), out.String())

	hb := fleet.StatusKey("writers/w-hb")
	h, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(hb)})
	require.NoError(t, err, "the cycle must write a heartbeat at %s", hb)
	assert.Equal(t, types.ServerSideEncryptionAwsKms, h.ServerSideEncryption, "%s must be SSE-KMS", hb)
	assert.Equal(t, key, aws.ToString(h.SSEKMSKeyId), "%s must be under the fleet key", hb)
}
