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
		t.Log(err)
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
			t.Log(err)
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
		err := judgeIncrementalParent(ctx, store(fleetRoleS3(e.s3, prefix, manifestObjectsOnly(prefix)), &notes), prev)
		t.Log(err)
		require.Error(t, err, notes.String())
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.ErrorContains(t, err, "--trust-plaintext-manifest")
	})
	t.Run("neither", func(t *testing.T) {
		var notes bytes.Buffer
		require.NoError(t, judgeIncrementalParent(ctx, store(fleetRoleS3(e.s3, prefix, nil), &notes), prev))
		assert.Contains(t, notes.String(), "can't be read")
		assert.Contains(t, notes.String(), v1)
	})
}
