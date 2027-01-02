package manifest

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keyedKMS is an in-memory KMS that, as the real one does, reports the key
// ARN a data key is generated under, an alias resolved to the key it points
// at, and the key that unwraps one. It counts the data keys it generates.
type keyedKMS struct {
	aliases   map[string]string // alias -> key ARN
	blobs     map[string]keyedBlob
	generated int
	genErr    error
	noKeyID   bool // generate and decrypt report no key
}

type keyedBlob struct {
	plain []byte
	key   string
}

func (f *keyedKMS) GenerateDataKey(_ context.Context, in *kms.GenerateDataKeyInput,
	_ ...func(*kms.Options)) (*kms.GenerateDataKeyOutput, error) {
	f.generated++
	if f.genErr != nil {
		return nil, f.genErr
	}
	key := aws.ToString(in.KeyId)
	if k, ok := f.aliases[key]; ok {
		key = k
	}
	if f.blobs == nil {
		f.blobs = map[string]keyedBlob{}
	}
	plain := make([]byte, 32)
	_, _ = rand.Read(plain)
	blob := fmt.Sprintf("blob-%d", len(f.blobs))
	f.blobs[blob+"|"+ctxString(in.EncryptionContext)] = keyedBlob{plain: append([]byte(nil), plain...), key: key}
	out := &kms.GenerateDataKeyOutput{Plaintext: plain, CiphertextBlob: []byte(blob)}
	if !f.noKeyID {
		out.KeyId = aws.String(key)
	}
	return out, nil
}

func (f *keyedKMS) Decrypt(_ context.Context, in *kms.DecryptInput, _ ...func(*kms.Options)) (*kms.DecryptOutput, error) {
	b, ok := f.blobs[string(in.CiphertextBlob)+"|"+ctxString(in.EncryptionContext)]
	if !ok || (in.KeyId != nil && aws.ToString(in.KeyId) != b.key) {
		return nil, errors.New("InvalidCiphertextException")
	}
	out := &kms.DecryptOutput{Plaintext: b.plain}
	if !f.noKeyID {
		out.KeyId = aws.String(b.key)
	}
	return out, nil
}

const (
	key2364   = "arn:aws:kms:us-east-1:111122223333:key/1111aaaa-0000-0000-0000-000000000000"
	other2364 = "arn:aws:kms:us-east-1:111122223333:key/2222bbbb-0000-0000-0000-000000000000"
	alias2364 = "alias/cargoship-data"
)

// TestJudgePartialKey pins the key a resume trusts an --encrypt-manifest
// upload's partial manifest under (#2364): only the upload's own key, an
// alias resolved to the key it points at now, by a data key generated under
// it, which costs a request only for an alias.
func TestJudgePartialKey(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, sealed, keyID string
		alias               string // what alias2364 points at
		genErr              error
		noKeyID             bool
		wantErr             string // "" trusts it
		keyErr              bool   // a *PartialManifestKeyError
		wantGenerated       int
	}{
		{name: "the upload's key", sealed: key2364, keyID: key2364},
		{name: "its key ID", sealed: key2364, keyID: "1111aaaa-0000-0000-0000-000000000000"},
		{name: "another key", sealed: other2364, keyID: key2364, keyErr: true,
			wantErr: "is sealed under KMS key " + other2364 + ", not under the upload's key, " + key2364},
		{name: "a key KMS didn't report", sealed: "", keyID: key2364, keyErr: true,
			wantErr: "KMS didn't report which key unwrapped its data key"},
		{name: "an alias of its key", sealed: key2364, keyID: alias2364, alias: key2364, wantGenerated: 1},
		{name: "an alias of another key", sealed: other2364, keyID: alias2364, alias: key2364, keyErr: true,
			wantGenerated: 1, wantErr: alias2364 + " (now key " + key2364 + ")"},
		{name: "an alias that can't be resolved", sealed: key2364, keyID: alias2364,
			genErr: errors.New("AccessDeniedException"), wantGenerated: 1, wantErr: "AccessDeniedException"},
		{name: "an alias KMS didn't resolve", sealed: key2364, keyID: alias2364, alias: key2364, noKeyID: true,
			wantGenerated: 1, wantErr: "KMS didn't report which key it names"},
		{name: "no key for the upload", sealed: key2364, keyID: "", wantGenerated: 0,
			wantErr: "a KMS client and key are required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := &keyedKMS{aliases: map[string]string{alias2364: tc.alias}, genErr: tc.genErr, noKeyID: tc.noKeyID}
			err := judgePartialKey(ctx, k, "u1", "s3://b/p/uploads/u1/"+PartialEncryptedManifestFileNameGZ, tc.sealed, tc.keyID)
			assert.Equal(t, tc.wantGenerated, k.generated, "data keys generated")
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			var ke *PartialManifestKeyError
			assert.Equal(t, tc.keyErr, errors.As(err, &ke), "a *PartialManifestKeyError")
			assert.Equal(t, tc.keyErr, errors.Is(err, ErrManifestKeyNotTrusted))
			assert.Equal(t, tc.keyErr, errors.Is(err, ErrManifestDowngrade))
		})
	}
}

// datedStore is a path-style S3 endpoint serving GETs of its objects, each
// with the Last-Modified S3 dates it by. Any other key is NoSuchKey.
type datedStore map[string]datedObject

type datedObject struct {
	data   []byte
	stored time.Time
}

func (o datedStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	obj, ok := o[key]
	if r.Method != http.MethodGet || !ok {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, "<Error><Code>NoSuchKey</Code><Key>%s</Key></Error>", key)
		return
	}
	if !obj.stored.IsZero() { // a zero date sends none
		w.Header().Set("Last-Modified", obj.stored.UTC().Format(http.TimeFormat))
	}
	_, _ = w.Write(obj.data)
}

// TestDownloadPartialManifestSealedUnder pins #2364: a resume of an
// --encrypt-manifest upload read its partial manifest under any key it could
// decrypt with, and a plaintext one in its place. It now trusts only one
// sealed under the upload's key, and a plaintext one only when S3 dates it
// before v0.43.0, when every such upload's partial manifest was encrypted.
func TestDownloadPartialManifestSealedUnder(t *testing.T) {
	ctx := context.Background()
	const (
		encKey   = "p/uploads/u1/" + PartialEncryptedManifestFileNameGZ
		plainKey = "p/uploads/u1/" + PartialManifestFileNameGZ
	)
	k := &keyedKMS{}
	m := &Manifest{Version: ManifestVersion, UploadID: "u1", SourcePath: "/src",
		Files: []FileEntry{{Path: "a.txt", Size: 3, S3Key: "uploads/u1/c", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	sealedUnder := func(key string) []byte {
		t.Helper()
		data, err := m.EncryptedPartialBytes(ctx, k, key)
		require.NoError(t, err)
		return data
	}
	plain := gzipManifest(t, m)
	before := encryptedPartialsSince.Add(-time.Hour)
	since := encryptedPartialsSince.Add(time.Hour)

	for _, tc := range []struct {
		name     string
		objects  datedStore
		wantErr  error
		notFound bool
		contains string
	}{
		{name: "sealed under its key", objects: datedStore{encKey: {sealedUnder(key2364), since}}},
		{name: "sealed under another key", objects: datedStore{encKey: {sealedUnder(other2364), since}},
			wantErr: ErrManifestKeyNotTrusted, contains: other2364},
		{name: "sealed under another key, over a plaintext one", wantErr: ErrManifestKeyNotTrusted,
			objects: datedStore{encKey: {sealedUnder(other2364), since}, plainKey: {plain, before}}},
		{name: "a plaintext one stored since v0.43.0", objects: datedStore{plainKey: {plain, since}},
			wantErr: ErrManifestDowngrade, contains: "s3://b/" + plainKey},
		{name: "a plaintext one an earlier release stored", objects: datedStore{plainKey: {plain, before}}},
		// #2403 review item 2: one S3 gives no date for was taken for one
		// stored before v0.43.0.
		{name: "a plaintext one S3 gives no date for", objects: datedStore{plainKey: {plain, time.Time{}}},
			wantErr: ErrManifestDowngrade, contains: "which S3 gave no date for (no Last-Modified)"},
		{name: "none", objects: datedStore{}, notFound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.objects)
			t.Cleanup(srv.Close)
			c := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
			got, err := DownloadPartialManifestSealedUnder(ctx, c, k, "b", "p", "u1", key2364)
			switch {
			case tc.notFound:
				require.Error(t, err)
				assert.True(t, IsNotFound(err), "no partial manifest is not-found, which a resume starts afresh on: %v", err)
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, got)
				assert.Contains(t, err.Error(), tc.contains)
			default:
				require.NoError(t, err)
				require.Len(t, got.Files, 1)
				assert.Equal(t, "a.txt", got.Files[0].Path)
			}
		})
	}
}
