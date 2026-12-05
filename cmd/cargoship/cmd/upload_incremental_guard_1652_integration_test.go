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

	t.Run("a genuine parent", func(t *testing.T) {
		const genuine = "incr-guard-1652-genuine"
		_, err := e.upload(t, src, genuine, "--kms-key-id", k)
		require.NoError(t, err)
		g := e.newUploadID(t, genuine)
		touchFile(t, src, "b.txt", "cargoship-test 1652 b, v2\n", time.Now().Add(-30*time.Minute))
		out, err := e.upload(t, src, genuine, "--kms-key-id", k, "--incremental", "--prev-manifest", e.prevManifestFile(t, genuine, g))
		require.NoError(t, err, out)
		assert.Len(t, versionsUnder(t, e, genuine), 2)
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
// version.
func TestUpload_IncrementalRefusesAnEncryptionDowngrade(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k := e.newKey(t)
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
