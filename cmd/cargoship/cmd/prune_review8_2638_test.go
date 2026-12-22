package cmd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

const (
	k1ARN2638 = "arn:aws:kms:us-west-2:111122223333:key/11111111-1111-1111-1111-111111111111"
	k1ID2638  = "11111111-1111-1111-1111-111111111111"
	k2ARN2638 = "arn:aws:kms:us-west-2:111122223333:key/22222222-2222-2222-2222-222222222222"
	k3ARN2638 = "arn:aws:kms:us-west-2:111122223333:key/33333333-3333-3333-3333-333333333333"
)

// kms2638 is how S3 reports an object stored under KMS key key, "" for a
// store that reports no key ID.
func kms2638(key string) manifest.StoredSSE {
	return manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: key}
}

// TestTrustedStoredSSE pins the #2638 review, round 8, 1 and 2: how prune
// stores the compaction of a chain a trust flag let a version of through,
// whose manifest is under a KMS key, by what CompactionKey found of the
// compaction's data. Under the key a read of the compaction judges it by, it
// is stored with SSE-S3, so a read without the flag refuses it. With the
// chain's data under K1 and K2 and the manifest under K1, it was stored under
// K1, which a read trusts for the data under K1; and on a store that reports
// SSE-KMS with no key ID, a manifest under its data's key was never seen to
// be.
func TestTrustedStoredSSE(t *testing.T) {
	sseS3 := manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAes256}
	keysErr := func(keys ...string) error {
		return fmt.Errorf("refusing: %w", &manifest.CompactionKeysError{Keys: keys})
	}
	failed := errors.New("HEAD s3://b/k: 500")
	tests := []struct {
		name    string
		sse     manifest.StoredSSE
		enc     manifest.ObjectEncryption
		err     error
		want    manifest.StoredSSE
		wantErr error
	}{
		{name: "data under several keys, the manifest under one of them", sse: kms2638(k1ARN2638),
			err: keysErr(k1ARN2638, k2ARN2638), want: sseS3},
		{name: "under the second of them", sse: kms2638(k2ARN2638), err: keysErr(k1ARN2638, k2ARN2638), want: sseS3},
		{name: "under one of them, by its bare key ID", sse: kms2638(k1ID2638), err: keysErr(k1ARN2638, k2ARN2638),
			want: sseS3},
		{name: "data under several keys, the manifest under none of them", sse: kms2638(k3ARN2638),
			err: keysErr(k1ARN2638, k2ARN2638), want: kms2638(k3ARN2638)},
		{name: "data under several keys and the manifest, all reported with no key ID", sse: kms2638(""),
			err: keysErr("", k2ARN2638), want: sseS3},
		{name: "the manifest under its data's key", sse: kms2638(k1ARN2638),
			enc: manifest.ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: k1ID2638}, want: sseS3},
		{name: "the manifest and its data reported with no key ID", sse: kms2638(""),
			enc: manifest.ObjectEncryption{Algorithm: "aws:kms"}, want: sseS3},
		{name: "the manifest with no key ID, its data under a key", sse: kms2638(""),
			enc: manifest.ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: k1ARN2638}, want: kms2638("")},
		{name: "the manifest under another key than its data's", sse: kms2638(k2ARN2638),
			enc: manifest.ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: k1ARN2638}, want: kms2638(k2ARN2638)},
		{name: "no data under a KMS key", sse: kms2638(k1ARN2638), want: kms2638(k1ARN2638)},
		{name: "the key of the data can't be shown", sse: kms2638(k1ARN2638),
			err: fmt.Errorf("x: %w", manifest.ErrDataStoredOver), want: sseS3},
		{name: "a HEAD that failed otherwise", sse: kms2638(k1ARN2638), err: failed, wantErr: failed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := trustedStoredSSE(tt.sse, tt.enc, tt.err)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestStoredAgain pins the #2638 review, round 8, 2: storedSSE compared the
// key of the object that shows how to store a compaction with the key its
// HEAD reports now by encryption.SameKey, which takes an empty key ID for no
// key. On a store that reports SSE-KMS with no key ID, every compacting prune
// was refused as stored again since.
func TestStoredAgain(t *testing.T) {
	kms := func(key string) manifest.ObjectEncryption {
		return manifest.ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: key}
	}
	tests := []struct {
		name   string
		object string
		sse    manifest.StoredSSE
		enc    manifest.ObjectEncryption
		want   bool
	}{
		{name: "under the same key", object: "p/k", sse: kms2638(k1ARN2638), enc: kms(k1ARN2638)},
		{name: "by its ARN and its bare key ID", object: "p/k", sse: kms2638(k1ID2638), enc: kms(k1ARN2638)},
		{name: "both reported with no key ID", object: "p/k", sse: kms2638(""), enc: kms("")},
		{name: "under another key", object: "p/k", sse: kms2638(k2ARN2638), enc: kms(k1ARN2638), want: true},
		{name: "now with no key ID", object: "p/k", sse: kms2638(""), enc: kms(k1ARN2638), want: true},
		{name: "now outside KMS", object: "p/k", sse: manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAes256},
			enc: kms(k1ARN2638), want: true},
		{name: "no object shows the key", sse: manifest.StoredSSE{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, storedAgain(tt.object, tt.sse, tt.enc))
		})
	}
}
