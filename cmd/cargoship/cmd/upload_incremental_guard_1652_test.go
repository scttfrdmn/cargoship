package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseIncrementalDowngrade pins #1652's rule for the encryption of the
// version an `upload --incremental` writes: no weaker than its
// --prev-manifest's, as sync's (#990). Another key is a rotation.
func TestRefuseIncrementalDowngrade(t *testing.T) {
	const key, other = "arn:aws:kms:us-east-1:123456789012:key/a", "arn:aws:kms:us-east-1:123456789012:key/b"
	tests := []struct {
		name            string
		enc             *manifest.EncryptionMetadata
		kmsKeyID        string
		encryptManifest bool
		want            string // "" = allowed
	}{
		{"an unencrypted parent", nil, "", false, ""},
		{"encryption added", nil, key, true, ""},
		{"the same key", &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}, key, false, ""},
		{"another key", &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}, other, false, ""},
		{"the key dropped", &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}, "", false, "--kms-key-id"},
		{"the manifest encryption kept", &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key, ManifestEncrypted: true}, key, true, ""},
		{"the manifest encryption dropped", &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key, ManifestEncrypted: true}, key, false, "--encrypt-manifest"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prev := &manifest.Manifest{UploadID: "20261205-parent", Encryption: tt.enc}
			err := refuseIncrementalDowngrade(prev, tt.kmsKeyID, tt.encryptManifest)
			if tt.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err))
			assert.ErrorContains(t, err, tt.want)
			assert.ErrorContains(t, err, "upload 20261205-parent")
			assert.ErrorContains(t, err, "without --incremental")
		})
	}
}

// TestRefuseHeadDowngrade pins the #1652 review's rule for the HEAD a new
// version follows: no weaker than it either. --prev-manifest's own version
// is refuseIncrementalDowngrade's, so it is skipped here.
func TestRefuseHeadDowngrade(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:123456789012:key/a"
	plain := &manifest.Manifest{UploadID: "u1", VersionOrdinal: 1}
	encrypted := &manifest.Manifest{UploadID: "u2", VersionOrdinal: 2,
		Encryption: &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key, ManifestEncrypted: true}}
	assert.NoError(t, refuseHeadDowngrade(nil, "u1", "", false))
	assert.NoError(t, refuseHeadDowngrade([]*manifest.Manifest{plain}, "u0", "", false))
	assert.NoError(t, refuseHeadDowngrade([]*manifest.Manifest{encrypted}, "u2", "", false), "--prev-manifest's is judged elsewhere")
	assert.NoError(t, refuseHeadDowngrade([]*manifest.Manifest{encrypted}, "u1", key, true))
	err := refuseHeadDowngrade([]*manifest.Manifest{plain, encrypted}, "u1", key, false)
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err))
	assert.ErrorContains(t, err, "version 2 of this dataset (upload u2)")
	assert.ErrorContains(t, err, "--encrypt-manifest")
	assert.ErrorContains(t, err, "without --incremental")
}

// TestUpload_TrustPlaintextManifestNeedsIncremental pins #1652's flag to the
// one thing it shapes, as #1464 does for the others: without --incremental
// nothing is built on, so nothing is judged.
func TestUpload_TrustPlaintextManifestNeedsIncremental(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test\n"), 0o600))
	configHome(t, "") // a fake S3 endpoint, so nothing reaches AWS
	out, err := runRootAll(t, "upload", src, "s3://b/p", "--ignore-budget", "--trust-plaintext-manifest")
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "--trust-plaintext-manifest applies only with --incremental")
}
