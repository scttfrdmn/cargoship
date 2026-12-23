package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// head2654 answers a HEAD with out, or err, and records the key asked for.
type head2654 struct {
	out   *s3.HeadObjectOutput
	err   error
	asked *string
}

func (h head2654) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput,
	error) {
	*h.asked = aws.ToString(in.Key)
	return h.out, h.err
}

// TestRepairStoredUnder pins how balance --repair --execute stores the
// repair of a chain the guard let through with no flag (#2654): as its
// content records only when that is the key its manifest object, which
// the guard judged against its data, is stored under, and otherwise as that
// object is stored. A guard that judged no chain finds no data, so the
// manifest object is the evidence here; the emulator test drives the data's.
func TestRepairStoredUnder(t *testing.T) {
	const (
		recorded = "arn:aws:kms:us-east-1:111122223333:key/recorded"
		other    = "arn:aws:kms:us-east-1:111122223333:key/other"
		at       = "p/uploads/u1/manifest.json.gz"
	)
	kms := func(key string) *s3.HeadObjectOutput {
		return &s3.HeadObjectOutput{ETag: aws.String(`"e1"`), ServerSideEncryption: types.ServerSideEncryptionAwsKms,
			SSEKMSKeyId: aws.String(key), BucketKeyEnabled: aws.Bool(true)}
	}
	keyed := func(enc *manifest.EncryptionMetadata) *manifest.Manifest {
		return &manifest.Manifest{UploadID: "u1", Encryption: enc}
	}
	for _, tc := range []struct {
		name    string
		m       *manifest.Manifest
		head    head2654
		want    *manifest.StoredSSE
		asks    bool
		wantErr string
	}{
		{name: "the content records no key", m: keyed(nil)},
		{name: "the content records no data key", m: keyed(&manifest.EncryptionMetadata{Enabled: true})},
		{name: "a sealed manifest", m: keyed(&manifest.EncryptionMetadata{DataKMSKeyID: recorded, ManifestEncrypted: true})},
		{name: "stored under the key it records", m: keyed(&manifest.EncryptionMetadata{DataKMSKeyID: recorded}),
			head: head2654{out: kms(recorded)}, asks: true},
		{name: "stored under another key", m: keyed(&manifest.EncryptionMetadata{DataKMSKeyID: recorded}),
			head: head2654{out: kms(other)}, asks: true,
			want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: other, BucketKey: true}},
		{name: "stored with SSE-S3", m: keyed(&manifest.EncryptionMetadata{DataKMSKeyID: recorded}),
			head: head2654{out: &s3.HeadObjectOutput{ETag: aws.String(`"e1"`),
				ServerSideEncryption: types.ServerSideEncryptionAes256}}, asks: true,
			want: &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAes256}},
		{name: "stored with no encryption reported", m: keyed(&manifest.EncryptionMetadata{DataKMSKeyID: recorded}),
			head: head2654{out: &s3.HeadObjectOutput{ETag: aws.String(`"e1"`)}}, asks: true, want: &manifest.StoredSSE{}},
		{name: "stored again since the read", m: keyed(&manifest.EncryptionMetadata{DataKMSKeyID: recorded}),
			head: head2654{out: &s3.HeadObjectOutput{ETag: aws.String(`"e2"`), ServerSideEncryption: types.ServerSideEncryptionAwsKms,
				SSEKMSKeyId: aws.String(other)}}, asks: true, wantErr: "stored its manifest s3://b/" + at + " again"},
		{name: "a HEAD that fails", m: keyed(&manifest.EncryptionMetadata{DataKMSKeyID: recorded}),
			head: head2654{err: errors.New("throttled")}, asks: true, wantErr: "to tell how that is stored, failed: throttled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked string
			tc.head.asked = &asked
			g := manifest.NewManifestStorageGuard(nil, "b", "p", "u1")
			src := manifest.ManifestSource{Bucket: "b", Key: at, ETag: `"e1"`}
			got, err := repairStoredUnder(context.Background(), g, tc.head, "b", tc.m, src)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Contains(t, err.Error(), "so nothing was changed")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			if tc.asks {
				assert.Equal(t, at, asked, "with no data found under a key, the manifest object is the evidence")
			} else {
				assert.Empty(t, asked, "nothing to judge, so no HEAD")
			}
		})
	}
}
