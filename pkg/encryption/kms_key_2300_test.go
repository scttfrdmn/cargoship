package encryption

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
)

// TestDecryptManifestWithKey_ReturnsTheKeyKMSUsed pins #2300: the key a
// reader judges an encrypted manifest by is the one KMS reports it unwrapped
// the data key with, never the envelope's own KMSKeyID, which its writer
// chose. Only when KMS reports none does an envelope ID that names one key
// stand in: KMS was asked to check the data key against it.
func TestDecryptManifestWithKey_ReturnsTheKeyKMSUsed(t *testing.T) {
	const (
		used    = "arn:aws:kms:us-west-2:111122223333:key/used"
		claimed = "arn:aws:kms:us-west-2:111122223333:key/claimed"
	)
	id := ManifestIdentity{UploadID: "u-2300"}
	for _, tc := range []struct {
		name     string
		envelope string // the envelope's KMSKeyID
		reported string // DecryptOutput.KeyId
		want     string
	}{
		{name: "KMS reports the key", envelope: claimed, reported: used, want: used},
		{name: "an alias envelope, KMS reports the key", envelope: "alias/x", reported: used, want: used},
		{name: "KMS reports none: the key it checked", envelope: claimed, want: claimed},
		{name: "KMS reports none, and the envelope names an alias", envelope: "alias/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mock := &MockKMSClient{}
			sealed, err := NewKMSEncryptor(mock, claimed).EncryptManifest(ctx, []byte(`{"upload_id":"u-2300"}`), id)
			if err != nil {
				t.Fatal(err)
			}
			sealed.KMSKeyID = tc.envelope
			mock.decryptFunc = func(_ context.Context, in *kms.DecryptInput, _ ...func(*kms.Options)) (*kms.DecryptOutput, error) {
				out := &kms.DecryptOutput{Plaintext: in.CiphertextBlob[len("encrypted:"):]}
				if tc.reported != "" {
					out.KeyId = aws.String(tc.reported)
				}
				return out, nil
			}
			plain, key, err := DecryptManifestBytesWithKey(ctx, mock, sealed, id)
			if err != nil {
				t.Fatal(err)
			}
			if string(plain) != `{"upload_id":"u-2300"}` {
				t.Errorf("plaintext %q", plain)
			}
			if key != tc.want {
				t.Errorf("key %q, want %q", key, tc.want)
			}
		})
	}
}

// TestDecryptManifestWithKey_NoKeyOnFailure: a manifest that doesn't
// decrypt names no key.
func TestDecryptManifestWithKey_NoKeyOnFailure(t *testing.T) {
	ctx := context.Background()
	mock := &MockKMSClient{}
	id := ManifestIdentity{UploadID: "u-2300"}
	sealed, err := NewKMSEncryptor(mock, "arn:aws:kms:us-west-2:111122223333:key/k").EncryptManifest(ctx, []byte(`{}`), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, key, err := DecryptManifestBytesWithKey(ctx, mock, sealed, ManifestIdentity{UploadID: "another"}); err == nil || key != "" {
		t.Fatalf("got key %q, err %v; want an error and no key", key, err)
	}
}

// TestSameKey pins which KMS key identifiers name one key (#2300): S3 and KMS
// report a key ARN, a caller or an emulator may give its key ID, and a
// multi-region key's replicas share their key ID across regions.
func TestSameKey(t *testing.T) {
	const arn = "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{arn, arn, true},
		{arn, "1234abcd-12ab-34cd-56ef-1234567890ab", true},
		{"1234abcd-12ab-34cd-56ef-1234567890ab", arn, true},
		{arn, "arn:aws:kms:us-west-2:111122223333:key/0000abcd-12ab-34cd-56ef-1234567890ab", false},
		{arn, "arn:aws:kms:us-west-2:444455556666:key/1234abcd-12ab-34cd-56ef-1234567890ab", false},
		{arn, "arn:aws:kms:us-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab", false},
		{arn, "arn:aws-cn:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab", false},
		{"arn:aws:kms:us-west-2:111122223333:key/mrk-1234", "arn:aws:kms:eu-west-1:111122223333:key/mrk-1234", true},
		{"arn:aws:kms:us-west-2:111122223333:key/mrk-1234", "arn:aws:kms:eu-west-1:444455556666:key/mrk-1234", false},
		{"alias/x", "alias/x", true},
		{"alias/x", arn, false},
		{"arn:aws:kms:us-west-2:111122223333:alias/x", arn, false},
		{"", "", false},
		{arn, "", false},
		{"arn:aws:s3:::bucket/key/1234abcd-12ab-34cd-56ef-1234567890ab", arn, false},
	} {
		if got := SameKey(tc.a, tc.b); got != tc.want {
			t.Errorf("SameKey(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
