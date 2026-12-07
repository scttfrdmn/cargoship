//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// reputWithoutSSE writes key's bytes back unchanged but without SSE-KMS, as
// someone who can write to the bucket but can't use the key would (#1629):
// the object is then stored under the bucket's default encryption.
func (e *uploadEmulator) reputWithoutSSE(t *testing.T, key string) {
	t.Helper()
	ctx := context.Background()
	out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	body, err := io.ReadAll(out.Body)
	_ = out.Body.Close()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key), Body: bytes.NewReader(body)})
	require.NoError(t, err)
}

// replaceEncryptedManifest replaces upload id's encrypted manifest with a
// plaintext copy that no longer says it was encrypted, stored under the
// bucket's default encryption (#1629).
func (e *uploadEmulator) replaceEncryptedManifest(t *testing.T, prefix, id string) {
	t.Helper()
	ctx := context.Background()
	m, src, err := manifest.DownloadFromS3WithSource(ctx, e.s3, e.kms, e.bucket, prefix, id)
	require.NoError(t, err)
	require.True(t, src.Encrypted, "the version's manifest is encrypted to begin with")
	m.Encryption.ManifestEncrypted = false
	data, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	e.deleteKeys(t, src.Key)
}

// versionsUnder returns the upload IDs under prefix with a final manifest, of
// either form, sorted.
func versionsUnder(t *testing.T, e *uploadEmulator, prefix string) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, k := range e.keys(t, prefix) {
		id, name, ok := strings.Cut(strings.TrimPrefix(k, prefix+"/uploads/"), "/")
		if ok && isFinalManifestName(name) {
			seen[id] = true
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// TestSync_RefusesToBuildOnAParentTheGuardRefuses pins #1629: sync read the
// version it builds on without ManifestStorageGuard. A plaintext manifest put
// back over KMS data without the key, which verify --deep and restore refuse,
// was diffed against and chained to, so every later version failed to
// restore and nothing said so until a restore. sync now judges the chain it
// builds on as a read does, and refuses with the opt-out named.
func TestSync_RefusesToBuildOnAParentTheGuardRefuses(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1629 a\n", "b.txt": "cargoship-test 1629 b\n"})
	const prefix = "parent1629"
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k))
	ids := versionsUnder(t, e, prefix)
	require.Len(t, ids, 1)
	e.reputWithoutSSE(t, manifest.UploadKey(prefix, ids[0], manifest.ManifestFileNameGZ))

	t.Run("dry run", func(t *testing.T) {
		err := e.sync(t, src, prefix, "--kms-key-id", k, "--dry-run")
		require.Error(t, err, "a dry run reports what sync would do, and it would refuse")
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.ErrorContains(t, err, "--trust-plaintext-manifest")
	})
	touchFile(t, src, "a.txt", "cargoship-test 1629 a, v2\n", time.Now().Add(-time.Hour))
	t.Run("sync", func(t *testing.T) {
		err := e.sync(t, src, prefix, "--kms-key-id", k)
		t.Log(err)
		require.Error(t, err)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.ErrorContains(t, err, "--trust-plaintext-manifest")
		assert.ErrorContains(t, err, "--force")
		assert.Len(t, versionsUnder(t, e, prefix), 1, "no version is built on it")
	})
	t.Run("trusted on request", func(t *testing.T) {
		require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k, "--trust-plaintext-manifest"))
		assert.Len(t, versionsUnder(t, e, prefix), 2)
	})
}

// TestRunOneSync_RefusesAParentTheGuardRefuses pins #1629 for ghostship: the
// agent cycle reads its previous version as sync does. A write-only writer
// may read its manifests but not its data, so it can't see the data's key;
// it judges the manifest by the key the manifest records its data under. A
// genuine chain still builds; the one put back without the key fails the
// cycle, which the heartbeat reports, and writes nothing.
func TestRunOneSync_RefusesAParentTheGuardRefuses(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	k := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1629 a\n", "b.txt": "cargoship-test 1629 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
	p.enc = syncEncryption{kmsKeyID: k, kmsClient: e.kms}

	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test 1629 a, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "a genuine chain builds")
	require.Equal(t, deltaSourceS3, res.DeltaSource, "the writer reads its plaintext manifests")
	ids := versionsUnder(t, e, p.prefix)
	require.Len(t, ids, 2)

	e.reputWithoutSSE(t, manifest.UploadKey(p.prefix, res.Result.UploadID, manifest.ManifestFileNameGZ))
	touchFile(t, src, "b.txt", "cargoship-test 1629 b, v3\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	t.Log(err)
	require.Error(t, err)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.ErrorContains(t, err, "cargoship sync --force")
	assert.Len(t, versionsUnder(t, e, p.prefix), 2, "no version is built on it")
}

// TestRunOneSync_RefusesACachedParentWhoseManifestWasReplaced pins #1629 for
// a writer that can't read its manifests and diffs against its manifest
// cache. The cache records the version this writer wrote last, and how it
// wrote it; the version's manifest in S3 must still be in that form. An
// encrypted manifest replaced by a plaintext one fails the cycle. #1784: the
// way past is to remove the cache entry, which the refusal names; a
// `cargoship sync --force`, which it named before, left the cycles on the
// entry, refused again. With the entry gone the next cycle uploads a full
// version of a new dataset.
func TestRunOneSync_RefusesACachedParentWhoseManifestWasReplaced(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	k := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1629 a\n", "b.txt": "cargoship-test 1629 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.enc = syncEncryption{kmsKeyID: k, encryptManifest: true, kmsClient: noDirectDecrypt(e.kms)}

	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test 1629 a, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "a genuine cached parent builds")
	require.Equal(t, deltaSourceCache, res.DeltaSource)
	require.Len(t, versionsUnder(t, e, p.prefix), 2)

	e.replaceEncryptedManifest(t, p.prefix, res.Result.UploadID)
	touchFile(t, src, "b.txt", "cargoship-test 1629 b, v3\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	t.Log(err)
	require.Error(t, err)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	entries, gerr := filepath.Glob(filepath.Join(p.manifestCache.Dir(), "*.json"))
	require.NoError(t, gerr)
	require.Len(t, entries, 1, "the source's one cache entry")
	assert.ErrorContains(t, err, "`docker compose exec ghostship rm '"+entries[0]+"'`")
	assert.NotContains(t, err.Error(), "run `cargoship sync --force` once for this source and writer")
	assert.Len(t, versionsUnder(t, e, p.prefix), 2, "no version is built on it")

	require.NoError(t, os.Remove(entries[0]))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err, "with the entry removed the cycle has nothing to build on")
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Len(t, versionsUnder(t, e, p.prefix), 3)
}
