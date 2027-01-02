package manifest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// objectStore is a minimal path-style S3 endpoint serving GETs from a map of
// keys. Any other key is S3's NoSuchKey.
type objectStore map[string][]byte

func (o objectStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	data, ok := o[key]
	if r.Method != http.MethodGet || !ok {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, "<Error><Code>NoSuchKey</Code><Key>%s</Key></Error>", key)
		return
	}
	_, _ = w.Write(data)
}

func newObjectStore(t *testing.T, objects objectStore) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(objects)
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
	})
}

func gzipManifest(t *testing.T, m *Manifest) []byte {
	t.Helper()
	data, err := m.ToJSONCompressed()
	require.NoError(t, err)
	return data
}

// TestDownloadFromS3WithDecryption_RefusesPlantedPlaintext pins #1039. With no
// encrypted manifest present, the reader fell back to manifest.json.gz and
// accepted it even when it said the upload's manifest was encrypted. Anyone who
// can write to the bucket could delete the encrypted manifest and plant a
// plaintext one listing fewer files, and verify --deep passed on it. cargoship
// never writes a plaintext manifest that claims manifest encryption (#1001), so
// one is refused as a downgrade.
func TestDownloadFromS3WithDecryption_RefusesPlantedPlaintext(t *testing.T) {
	ctx := context.Background()
	const key = "p/uploads/u1/" + ManifestFileNameGZ
	for name, enc := range map[string]*EncryptionMetadata{
		"manifest_encrypted":  {Enabled: true, DataKMSKeyID: "dk", ManifestEncrypted: true, ManifestKMSKeyID: "mk"},
		"manifest_kms_key_id": {ManifestKMSKeyID: "mk"},
		"encrypted_dek":       {EncryptedDEK: "ZGVr"},
		"algorithm":           {Algorithm: "AES-256-GCM"},
	} {
		t.Run(name, func(t *testing.T) {
			planted := &Manifest{Version: ManifestVersion, UploadID: "u1", Bucket: "b", Prefix: "p", Encryption: enc,
				Files: []FileEntry{{Path: "kept.txt", Size: 1, S3Key: "uploads/u1/c", ObjectETag: "e", Mode: new(uint32(0o644))}}}
			client := newObjectStore(t, objectStore{key: gzipManifest(t, planted)})

			_, err := DownloadFromS3WithDecryption(ctx, client, &fakeKMS{}, "b", "p", "u1")
			require.Error(t, err, "a plaintext manifest that claims encryption must be refused")
			assert.Contains(t, err.Error(), "downgrade")
			assert.Contains(t, err.Error(), key, "the error names the object")
		})
	}

	// A genuine plaintext manifest still reads, including one whose data is
	// SSE-KMS (--kms-key-id without --encrypt-manifest).
	for name, enc := range map[string]*EncryptionMetadata{
		"no encryption": nil,
		"data key only": {Enabled: true, DataKMSKeyID: "dk"},
	} {
		t.Run(name, func(t *testing.T) {
			genuine := &Manifest{Version: ManifestVersion, UploadID: "u1", Bucket: "b", Prefix: "p", Encryption: enc}
			client := newObjectStore(t, objectStore{key: gzipManifest(t, genuine)})
			m, err := DownloadFromS3WithDecryption(ctx, client, &fakeKMS{}, "b", "p", "u1")
			require.NoError(t, err)
			assert.Equal(t, "u1", m.UploadID)
		})
	}
}

// TestDownloadFromS3WithSource pins which form a read reports (#1039), for
// verify and info to print.
func TestDownloadFromS3WithSource(t *testing.T) {
	ctx := context.Background()
	plainKey := "p/uploads/u1/" + ManifestFileNameGZ
	plain := &Manifest{Version: ManifestVersion, UploadID: "u1", Bucket: "b", Prefix: "p"}
	client := newObjectStore(t, objectStore{plainKey: gzipManifest(t, plain)})
	m, src, err := DownloadFromS3WithSource(ctx, client, &fakeKMS{}, "b", "p", "u1")
	require.NoError(t, err)
	assert.Equal(t, "u1", m.UploadID)
	assert.Equal(t, ManifestSource{Bucket: "b", Key: plainKey}, src)
	assert.Equal(t, "plaintext (not authenticated), s3://b/"+plainKey, src.String())

	// The encrypted form, as UploadToS3WithEncryption writes it uncompressed.
	k := &fakeKMS{}
	sealedM := &Manifest{Version: ManifestVersion, UploadID: "u2", Bucket: "b", Prefix: "p",
		Encryption: &EncryptionMetadata{ManifestEncrypted: true, ManifestKMSKeyID: "mk"}}
	inner, err := sealedM.ToJSON()
	require.NoError(t, err)
	sealed, err := encryption.NewKMSEncryptor(k, "mk").EncryptManifest(ctx, inner, encryption.ManifestIdentity{UploadID: "u2"})
	require.NoError(t, err)
	wrapper, err := json.Marshal(sealed)
	require.NoError(t, err)
	encKey := "p/uploads/u2/" + EncryptedManifestFileName
	client = newObjectStore(t, objectStore{encKey: wrapper})
	m, src, err = DownloadFromS3WithSource(ctx, client, k, "b", "p", "u2")
	require.NoError(t, err)
	assert.Equal(t, "u2", m.UploadID)
	// #2300: the key it is sealed under is the one KMS reports, not the
	// envelope's "mk".
	assert.Equal(t, ManifestSource{Bucket: "b", Key: encKey, Encrypted: true, KeyID: "arn:aws:kms:us-east-1:111122223333:key/k"}, src)
	assert.Equal(t, "encrypted (KMS envelope, authenticated as sealed under arn:aws:kms:us-east-1:111122223333:key/k), s3://b/"+encKey,
		src.String())

	// Its decrypted content planted in plaintext is a downgrade.
	client = newObjectStore(t, objectStore{"p/uploads/u2/" + ManifestFileNameGZ: gzipManifest(t, m)})
	_, src, err = DownloadFromS3WithSource(ctx, client, k, "b", "p", "u2")
	assert.ErrorIs(t, err, ErrManifestDowngrade)
	assert.Equal(t, ManifestSource{}, src)

	// The plain reader is unchanged: it has no encrypted form to prefer.
	_, err = DownloadFromS3(ctx, client, "b", "p", "u2")
	assert.NoError(t, err)
}
