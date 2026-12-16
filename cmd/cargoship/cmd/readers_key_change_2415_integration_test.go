//go:build integration

package cmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestReaders_TrustAKeyChangeOnlyWithBothKeys pins #2415 on the emulator. A
// read charged a change of key between two versions to the newer one alone,
// so --trust-manifest-key K, the operator's own key, accepted v2 under K
// built on a v1 someone resealed under OTHER, without b.txt and its data
// stored again under OTHER: verify --deep passed, and restore exited 0
// without b.txt. A change of key is now trusted only when both keys are, and
// the refusal names both keys and both versions.
func TestReaders_TrustAKeyChangeOnlyWithBothKeys(t *testing.T) {
	e := newUploadEmulator(t)
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "keychange2415"
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2415 a\n",
		"b.txt": "cargoship-test 2415 b\n",
	})
	_, err := e.syncUnder(t, src, prefix, key)
	require.NoError(t, err)
	_, err = e.syncUnder(t, src, prefix, key)
	require.NoError(t, err)
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0], vs[1]

	forged := *v1
	forged.Files, forged.TotalBytes = nil, 0
	for _, f := range v1.Files {
		if filepath.Base(f.Path) != "b.txt" {
			forged.Files = append(forged.Files, f)
			forged.TotalBytes += f.Size
		}
	}
	require.Len(t, forged.Files, len(v1.Files)-1)
	forged.TotalFiles = int64(len(forged.Files))
	e.storeDataUnder(t, prefix, v1.UploadID, other)
	e.sealUnder(t, &forged, other)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID

	assertRefused := func(t *testing.T, out string, err error) {
		t.Helper()
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		for _, s := range []string{"upload " + v2.UploadID, "upload " + v1.UploadID, key, other,
			"--trust-manifest-key " + other, "tampered with"} {
			assert.Contains(t, err.Error(), s)
		}
	}
	for _, trust := range []string{key, other} {
		t.Run("--trust-manifest-key "+trust, func(t *testing.T) {
			out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--trust-manifest-key", trust, "--region", testRegion)
			assertRefused(t, out, err)
			// Plain verify warns, and exits 0, as for any refusal.
			out, err = runOut(t, NewVerifyCmd(), url, "--trust-manifest-key", trust, "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, "The manifest is not trusted: upload "+v2.UploadID)
			assert.Contains(t, out, "--trust-manifest-key "+other)
			assert.Contains(t, out, "a change of key is trusted only with both keys")
			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--trust-manifest-key", trust, "--region", testRegion)
			assertRefused(t, out, err)
			assertNoFiles(t, dest)
		})
	}
}
