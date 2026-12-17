//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestWriters_RefuseToBuildOnAManifestSealedUnderAnotherKey pins #2363. After
// #2300, a read of a dataset judges an encrypted version by the key it is
// sealed under, but the writers' check of the chain they build on skipped
// encrypted versions. Someone who may write to the bucket and use a second
// KMS key the writer may decrypt with resealed v2 under it, tombstoning
// b.txt. The next sync built v3 on it, so v3 dropped b.txt too, and every
// later cycle built on the planted chain until a read refused it.
func TestWriters_RefuseToBuildOnAManifestSealedUnderAnotherKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "writers2363"
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2363 a\n",
		"b.txt": "cargoship-test 2363 b\n",
	})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	touchFile(t, src, "c.txt", "cargoship-test 2363 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0], vs[1]

	forged := *v2
	forged.DeletedPaths = append(append([]string(nil), v2.DeletedPaths...), pathOf(t, v1, "b.txt"))
	e.sealUnder(t, &forged, other)
	touchFile(t, src, "d.txt", "cargoship-test 2363 d\n", time.Now().Add(-time.Hour))
	sync := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		out, err := runOut(t, NewSyncCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion,
			"--kms-key-id", key, "--encrypt-manifest"}, args...)...)
		t.Log(out)
		return out, err
	}

	t.Run("sync refuses to build on it", func(t *testing.T) {
		out, err := sync(t)
		require.Error(t, err, "a sync must not build on a version sealed under another key:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), other)
		assert.Contains(t, err.Error(), "--trust-manifest-key "+other)
		assert.Len(t, encryptedVersions(t, e, prefix), 2, "no version is built on it")
	})
	t.Run("upload --incremental refuses to build on it", func(t *testing.T) {
		out, err := e.upload(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest", "--incremental",
			"--prev-manifest", e.decryptedPrevManifestFile(t, prefix, v2.UploadID))
		t.Log(out)
		require.Error(t, err, "an incremental upload must not build on it:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "--trust-manifest-key "+other)
		assert.Len(t, encryptedVersions(t, e, prefix), 2, "no version is built on it")
	})
	t.Run("trusted with its key, it builds on it", func(t *testing.T) {
		out, err := sync(t, "--trust-manifest-key", other)
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request (--trust-manifest-key "+other+")")
		assert.Len(t, encryptedVersions(t, e, prefix), 3)
	})
}

// TestRunOneSync_RefusesToBuildOnAManifestSealedUnderAnotherKey pins #2363 for
// a ghostship cycle: the chain each cycle builds on is judged by its keys as
// sync's is, and ghostship run's --trust-manifest-key notes it instead.
func TestRunOneSync_RefusesToBuildOnAManifestSealedUnderAnotherKey(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key, other := e.newKey(t), e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2363 a\n", "b.txt": "cargoship-test 2363 b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w2363", sourcePath: abs, region: testRegion,
		writerID: "w2363", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin", trackDeletes: true,
		enc: syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: e.kms}}
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "c.txt", "cargoship-test 2363 c\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	vs := encryptedVersions(t, e, p.prefix)
	require.Len(t, vs, 2)

	forged := *vs[1]
	forged.DeletedPaths = append(append([]string(nil), vs[1].DeletedPaths...), pathOf(t, vs[0], "b.txt"))
	e.sealUnder(t, &forged, other)
	require.NoError(t, os.WriteFile(filepath.Join(src, "d.txt"), []byte("cargoship-test 2363 d\n"), 0o600))

	_, err = runOneSync(ctx, p)
	require.Error(t, err, "a cycle must not build on a version sealed under another key")
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	// #2430 review: an agent run with a config lists its trusted keys there.
	assert.Contains(t, err.Error(), "list "+other+" in the config's trust_manifest_keys")
	assert.Len(t, encryptedVersions(t, e, p.prefix), 2, "no version is built on it")

	p.trustKeys = []string{other}
	_, err = runOneSync(ctx, p)
	require.NoError(t, err, "trusted, it builds on it")
	assert.Len(t, encryptedVersions(t, e, p.prefix), 3)
}
