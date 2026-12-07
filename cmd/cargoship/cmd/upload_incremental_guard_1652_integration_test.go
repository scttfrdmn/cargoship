//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// judgeParent is judgeIncrementalParent's refusal, without the chain it
// returns for the source-root check (#1827).
func judgeParent(ctx context.Context, store syncManifestStore, prev *manifest.Manifest, way incrementalWay) error {
	_, err := judgeIncrementalParent(ctx, store, prev, way)
	return err
}

// decryptedPrevManifestFile writes upload id's manifest under prefix to a
// file for --prev-manifest, decrypting an encrypted one.
func (e *uploadEmulator) decryptedPrevManifestFile(t *testing.T, prefix, id string) string {
	t.Helper()
	m, err := manifest.DownloadFromS3WithDecryption(context.Background(), e.s3, e.kms, e.bucket, prefix, id)
	require.NoError(t, err)
	data, err := m.ToJSON()
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), id+".json")
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

// TestUpload_IncrementalRefusesAParentTheGuardRefuses pins #1652, #1629 for
// `upload --incremental`: the version it builds on was never judged as a
// read judges it. A plaintext manifest put back over KMS data without the
// key, which verify --deep and restore refuse, was built on, so every later
// version failed to restore. The chain is now judged first and refused with
// the opt-out named; --trust-plaintext-manifest accepts it.
func TestUpload_IncrementalRefusesAParentTheGuardRefuses(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
	const prefix = "incr-guard-1652"
	_, err := e.upload(t, src, prefix, "--kms-key-id", k)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	prev := e.prevManifestFile(t, prefix, v1)
	touchFile(t, src, "a.txt", "cargoship-test 1652 a, v2\n", time.Now().Add(-time.Hour))

	t.Run("a genuine parent, and its chain", func(t *testing.T) {
		const genuine = "incr-guard-1652-genuine"
		gsrc := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
		_, err := e.upload(t, gsrc, genuine, "--kms-key-id", k)
		require.NoError(t, err)
		g1 := e.newUploadID(t, genuine)
		touchFile(t, gsrc, "a.txt", "cargoship-test 1652 a, v2\n", time.Now().Add(-time.Hour))
		out, err := e.upload(t, gsrc, genuine, "--kms-key-id", k, "--incremental", "--prev-manifest", e.prevManifestFile(t, genuine, g1))
		require.NoError(t, err, out)
		g2 := e.newUploadID(t, genuine, g1)
		touchFile(t, gsrc, "b.txt", "cargoship-test 1652 b, v3\n", time.Now().Add(-30*time.Minute))
		out, err = e.upload(t, gsrc, genuine, "--kms-key-id", k, "--incremental", "--prev-manifest", e.prevManifestFile(t, genuine, g2))
		require.NoError(t, err, out)
		assert.Len(t, versionsUnder(t, e, genuine), 3)
	})

	e.reputWithoutSSE(t, manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ))
	t.Run("a plaintext manifest stored without the key", func(t *testing.T) {
		out, err := e.upload(t, src, prefix, "--kms-key-id", k, "--incremental", "--prev-manifest", prev)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.ErrorContains(t, err, "--trust-plaintext-manifest")
		assert.Len(t, versionsUnder(t, e, prefix), 1, "no version is built on it")
	})
	t.Run("trusted on request", func(t *testing.T) {
		out, err := e.upload(t, src, prefix, "--kms-key-id", k, "--incremental", "--prev-manifest", prev, "--trust-plaintext-manifest")
		require.NoError(t, err, out)
		assert.Len(t, versionsUnder(t, e, prefix), 2)
	})
}

// TestUpload_IncrementalRefusesAnEncryptionDowngrade pins #1652's second
// defect, #990 for `upload --incremental`: unlike sync, it wrote the next
// version of an encrypted dataset without the key, or with a plaintext
// manifest listing the changed files. Each is a usage error that writes no
// version; with the parent's encryption kept, the version builds.
func TestUpload_IncrementalRefusesAnEncryptionDowngrade(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k := e.newKey(t)
	t.Run("the encryption kept", func(t *testing.T) {
		const prefix = "incr-downgrade-none"
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
		_, err := e.upload(t, src, prefix, "--kms-key-id", k, "--encrypt-manifest")
		require.NoError(t, err)
		v1 := e.newUploadID(t, prefix)
		touchFile(t, src, "a.txt", "cargoship-test 1652 a, v2\n", time.Now().Add(-time.Hour))
		out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.decryptedPrevManifestFile(t, prefix, v1),
			"--kms-key-id", k, "--encrypt-manifest")
		require.NoError(t, err, out)
		assert.Len(t, versionsUnder(t, e, prefix), 2)
	})
	for _, tc := range []struct {
		name, prefix  string
		first, second []string
	}{
		{"the data key dropped", "incr-downgrade-key", []string{"--kms-key-id", k}, nil},
		{"the manifest encryption dropped", "incr-downgrade-manifest", []string{"--kms-key-id", k, "--encrypt-manifest"}, []string{"--kms-key-id", k}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
			_, err := e.upload(t, src, tc.prefix, tc.first...)
			require.NoError(t, err)
			v1 := e.newUploadID(t, tc.prefix)
			prev := e.decryptedPrevManifestFile(t, tc.prefix, v1)
			touchFile(t, src, "a.txt", "cargoship-test 1652 a, v2\n", time.Now().Add(-time.Hour))

			out, err := e.upload(t, src, tc.prefix, append([]string{"--incremental", "--prev-manifest", prev}, tc.second...)...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Len(t, versionsUnder(t, e, tc.prefix), 1, "no version is written under weaker encryption")
		})
	}
}

// TestJudgeIncrementalParent_ARoleThatCantReadIt pins #1652 for a role that
// can't read what the guard reads. One that may read the manifests but not
// the data judges each version by the key its manifest records (CheckChain,
// #1629), so the planted parent is still refused. One that may read neither
// can't judge it: it warns and goes on, as the other --prev-manifest checks
// do for that role.
func TestJudgeIncrementalParent_ARoleThatCantReadIt(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	ctx := context.Background()
	k := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
	const prefix = "incr-guard-1652-role"
	_, err := e.upload(t, src, prefix, "--kms-key-id", k)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	prev, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	e.reputWithoutSSE(t, manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ))
	store := func(c *s3.Client, notes io.Writer) syncManifestStore {
		return syncManifestStore{s3: c, kms: e.kms, bucket: e.bucket, prefix: prefix, parent: parentCheck{notes: notes}}
	}

	t.Run("its manifests but not its data", func(t *testing.T) {
		var notes bytes.Buffer
		err := judgeParent(ctx, store(fleetRoleS3(e.s3, prefix, manifestObjectsOnly(prefix)), &notes), prev, incrementalWay{})
		require.Error(t, err, notes.String())
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.ErrorContains(t, err, "--trust-plaintext-manifest")
	})
	t.Run("neither", func(t *testing.T) {
		var notes bytes.Buffer
		require.NoError(t, judgeParent(ctx, store(fleetRoleS3(e.s3, prefix, nil), &notes), prev, incrementalWay{}))
		assert.Contains(t, notes.String(), "can't be read")
		assert.Contains(t, notes.String(), v1)
	})
}

// legacyPlaintextChild rewrites upload id's encrypted manifest as the
// plaintext one an older CargoShip wrote for a version uploaded with
// --kms-key-id but without --encrypt-manifest: stored under the data's key,
// recording the key and no manifest encryption.
func (e *uploadEmulator) legacyPlaintextChild(t *testing.T, prefix, id, key string) {
	t.Helper()
	ctx := context.Background()
	m, src, err := manifest.DownloadFromS3WithSource(ctx, e.s3, e.kms, e.bucket, prefix, id)
	require.NoError(t, err)
	require.True(t, src.Encrypted)
	m.Encryption = &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	e.deleteKeys(t, src.Key)
}

// TestUpload_IncrementalOnAChainOfMixedManifests pins the #1652 review's
// first finding: the chain was read in the form of --prev-manifest's own
// manifest, so a plaintext version built on an encrypted one, as `upload
// --incremental --kms-key-id` without --encrypt-manifest wrote before
// v0.52.0, asked for its parent's plaintext manifest, found none, and the
// upload failed. A restore reads that chain.
func TestUpload_IncrementalOnAChainOfMixedManifests(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k := e.newKey(t)
	const prefix = "incr-guard-1652-mixed"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
	_, err := e.upload(t, src, prefix, "--kms-key-id", k, "--encrypt-manifest")
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	touchFile(t, src, "a.txt", "cargoship-test 1652 a, v2\n", time.Now().Add(-time.Hour))
	out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.decryptedPrevManifestFile(t, prefix, v1),
		"--kms-key-id", k, "--encrypt-manifest")
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	e.legacyPlaintextChild(t, prefix, v2, k)

	touchFile(t, src, "b.txt", "cargoship-test 1652 b, v3\n", time.Now().Add(-30*time.Minute))
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v2), "--kms-key-id", k)
	require.NoError(t, err, out)
	assert.Len(t, versionsUnder(t, e, prefix), 3)
}

// TestUpload_IncrementalOnAChainThatDoesntResolve pins the #1652 review's
// second finding: a chain that can't be resolved, here an ancestor's
// manifest deleted by hand, is refused, since the new version wouldn't
// restore the files it doesn't change. The refusal names the way out.
func TestUpload_IncrementalOnAChainThatDoesntResolve(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "incr-guard-1652-broken"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
	_, err := e.upload(t, src, prefix)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	touchFile(t, src, "a.txt", "cargoship-test 1652 a, v2\n", time.Now().Add(-time.Hour))
	out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	e.deleteKeys(t, manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ))

	touchFile(t, src, "b.txt", "cargoship-test 1652 b, v3\n", time.Now().Add(-30*time.Minute))
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v2))
	require.Error(t, err, out)
	assert.ErrorContains(t, err, v1)
	assert.ErrorContains(t, err, "upload without --incremental")
	assert.Equal(t, []string{v2}, versionsUnder(t, e, prefix), "no version is built on it")
}

// TestUpload_IncrementalOnAReplacedEncryptedManifest pins the #1652
// review's third finding: --prev-manifest records an encrypted manifest, and
// the destination holds only a plaintext one in its place (#1629's shape).
// That was "couldn't be checked … Retry", which no retry passes. It is a
// downgrade, refused as a written manifest's is (CheckWrittenManifest).
func TestUpload_IncrementalOnAReplacedEncryptedManifest(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k := e.newKey(t)
	const prefix = "incr-guard-1652-replaced"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
	_, err := e.upload(t, src, prefix, "--kms-key-id", k, "--encrypt-manifest")
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	prev := e.decryptedPrevManifestFile(t, prefix, v1)
	e.replaceEncryptedManifest(t, prefix, v1)

	touchFile(t, src, "a.txt", "cargoship-test 1652 a, v2\n", time.Now().Add(-time.Hour))
	out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev, "--kms-key-id", k, "--encrypt-manifest")
	require.Error(t, err, out)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.NotContains(t, err.Error(), "Retry")
	assert.Equal(t, []string{v1}, versionsUnder(t, e, prefix))
}

// TestUpload_IncrementalNoWeakerThanHead pins the #1652 review's fourth
// finding: the new version is numbered after the dataset's HEAD (#1562), so
// it becomes HEAD, but its encryption was held only to --prev-manifest's.
// Built on a plaintext v1 with an encrypted v2 as HEAD, it wrote a plaintext
// v3 as HEAD. It is refused as a downgrade from HEAD.
func TestUpload_IncrementalNoWeakerThanHead(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k := e.newKey(t)
	const prefix = "incr-guard-1652-head"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1652 a\n", "b.txt": "cargoship-test 1652 b\n"})
	_, err := e.upload(t, src, prefix)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	prev := e.prevManifestFile(t, prefix, v1)
	touchFile(t, src, "a.txt", "cargoship-test 1652 a, v2\n", time.Now().Add(-time.Hour))
	out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev, "--kms-key-id", k, "--encrypt-manifest")
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)

	touchFile(t, src, "b.txt", "cargoship-test 1652 b, v3\n", time.Now().Add(-30*time.Minute))
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev)
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, v2)
	assert.Len(t, versionsUnder(t, e, prefix), 2, "no version is written under weaker encryption than HEAD")
}
