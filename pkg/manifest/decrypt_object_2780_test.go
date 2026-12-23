package manifest

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// TestDecryptManifestObject pins #2780: an encrypted final manifest found
// by its key decrypts as one of the upload it is sealed for, plain or
// gzipped, and as one of any other upload fails (CSH-SEC-004), as a read by
// prefix and upload ID does.
func TestDecryptManifestObject(t *testing.T) {
	ctx := context.Background()
	k := &fakeKMS{}
	m := &Manifest{Version: ManifestVersion, UploadID: "u2", Bucket: "b", Prefix: "/p",
		Encryption: &EncryptionMetadata{ManifestEncrypted: true, ManifestKMSKeyID: "mk"}}
	inner, err := m.ToJSON()
	require.NoError(t, err)
	sealed, err := encryption.NewKMSEncryptor(k, "mk").EncryptManifest(ctx, inner, encryption.ManifestIdentity{UploadID: "u2"})
	require.NoError(t, err)
	wrapper, err := json.Marshal(sealed)
	require.NoError(t, err)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, err = zw.Write(wrapper)
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	for name, tc := range map[string]struct {
		data    []byte
		gzipped bool
	}{EncryptedManifestFileName: {wrapper, false}, EncryptedManifestFileNameGZ: {gz.Bytes(), true}} {
		t.Run(name, func(t *testing.T) {
			got, err := DecryptManifestObject(ctx, k, tc.data, tc.gzipped, "u2")
			require.NoError(t, err)
			assert.Equal(t, "u2", got.UploadID)
			assert.Equal(t, "/p", got.Prefix)

			_, err = DecryptManifestObject(ctx, k, tc.data, tc.gzipped, "u3")
			assert.Error(t, err, "sealed for another upload")
		})
	}
	_, err = DecryptManifestObject(ctx, nil, wrapper, false, "u2")
	assert.ErrorContains(t, err, "a KMS client is required")
	_, err = DecryptManifestObject(ctx, k, []byte("not json"), false, "u2")
	assert.Error(t, err)
}
