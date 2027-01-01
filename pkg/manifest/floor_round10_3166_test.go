package manifest

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// sealedLater is the encrypted final manifest object a later release would
// write of m (UploadToS3WithEncryption): its gzipped JSON, as later changes
// it, sealed for m's upload, then gzipped.
func sealedLater(t *testing.T, k encryption.KMSClient, m *Manifest, later func(raw map[string]json.RawMessage)) []byte {
	t.Helper()
	plain, err := m.ToJSON()
	require.NoError(t, err)
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(plain, &raw))
	later(raw)
	plain, err = json.MarshalIndent(raw, "", "  ")
	require.NoError(t, err)
	sealed, err := encryption.NewKMSEncryptor(k, floorKMSKeyID).EncryptManifest(context.Background(),
		mustGzip(t, plain), encryption.ManifestIdentity{UploadID: m.UploadID})
	require.NoError(t, err)
	wrapper, err := json.MarshalIndent(sealed, "", "  ")
	require.NoError(t, err)
	return mustGzip(t, wrapper)
}

// TestEncryptedLaterManifest_GetsNoKMSAdvice pins #3166 review round 10,
// item 6 and rule G: an encrypted manifest a later release wrote, which
// decrypts, and requires a format feature this release doesn't know or is
// a newer major format version, said "exists but could not be read (the
// archive is not missing; check the KMS key and your access to it)" beside
// "upgrade cargoship to read it": the exemption asked for floor.ErrNewer,
// which such a manifest wasn't. It is now, and it gets the upgrade alone,
// once.
func TestEncryptedLaterManifest_GetsNoKMSAdvice(t *testing.T) {
	ctx := context.Background()
	for name, later := range map[string]func(raw map[string]json.RawMessage){
		"a later release's format feature": func(raw map[string]json.RawMessage) {
			for _, field := range []string{"format_features", "required_features"} {
				raw[field] = json.RawMessage(`["` + floor.Feature + `","floor-v0.59"]`)
			}
		},
		"a newer major format version": func(raw map[string]json.RawMessage) {
			raw["version"] = json.RawMessage(`"3.0"`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := &noConditionalStore{objects: map[string][]byte{}}
			k := &fakeKMS{}
			store.objects["/b/"+UploadKey("p", floorUploadID, EncryptedManifestFileNameGZ)] = sealedLater(t, k,
				floorManifest(true), later)
			m, _, err := DownloadFromS3WithOptions(ctx, storeClient(t, store), k, "b", "p", floorUploadID,
				DownloadOptions{})
			require.Error(t, err)
			assert.Nil(t, m)
			t.Log(err)
			assert.True(t, errors.Is(err, floor.ErrNewer), "a later release's manifest: %v", err)
			assert.True(t, errors.Is(err, ErrNeedsNewerCargoship), "%v", err)
			assert.False(t, errors.Is(err, ErrEncryptedManifest), "no missing KMS permission: %v", err)
			assert.NotContains(t, err.Error(), "KMS key")
			assert.NotContains(t, err.Error(), "your access")
			assert.NotContains(t, err.Error(), "could not be read")
			floortest.AssertEachWayOnOnce(t, err.Error(), floor.NewerWayOn)
		})
	}
}
