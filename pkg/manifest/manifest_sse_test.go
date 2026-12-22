package manifest

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// TestApplyManifestSSE pins #1016's rule: a manifest object is SSE-KMS under
// the upload's data key when it has one, and otherwise keeps the bucket default.
func TestApplyManifestSSE(t *testing.T) {
	for _, tc := range []struct {
		name string
		enc  *EncryptionMetadata
		want string
	}{
		{"no encryption", nil, ""},
		{"manifest encryption only", &EncryptionMetadata{ManifestEncrypted: true, ManifestKMSKeyID: "mk"}, ""},
		{"data key", &EncryptionMetadata{Enabled: true, DataKMSKeyID: "dk"}, "dk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &s3.PutObjectInput{}
			(&Manifest{Encryption: tc.enc}).applyManifestSSE(in)
			if tc.want == "" {
				if in.ServerSideEncryption != "" || in.SSEKMSKeyId != nil {
					t.Fatalf("SSE set without a data key: %v %v", in.ServerSideEncryption, aws.ToString(in.SSEKMSKeyId))
				}
				return
			}
			if in.ServerSideEncryption != types.ServerSideEncryptionAwsKms || aws.ToString(in.SSEKMSKeyId) != tc.want {
				t.Fatalf("got %v %q, want aws:kms %q", in.ServerSideEncryption, aws.ToString(in.SSEKMSKeyId), tc.want)
			}
		})
	}
}

// TestUploadToS3_StoredUnder pins #2614's StoredUnder: the manifest object is
// stored as the writer says, under the KMS key it gives, with its algorithm
// and Bucket Key setting (#2614 review: aws:kms:dsse and a Bucket Key were
// dropped), or the bucket's default for the zero StoredSSE, whatever key the
// manifest records for its data (applyManifestSSE).
func TestUploadToS3_StoredUnder(t *testing.T) {
	kms, dsse := types.ServerSideEncryptionAwsKms, types.ServerSideEncryptionAwsKmsDsse
	type stored struct{ sse, key, bucketKey string }
	for _, tc := range []struct {
		name     string
		recorded string
		opts     []WriteOption
		want     stored
	}{
		{name: "the key it records, by default", recorded: "dk", want: stored{sse: string(kms), key: "dk"}},
		{name: "the key given, not the one it records", recorded: "dk",
			opts: []WriteOption{StoredUnder(StoredSSE{Algorithm: kms, KMSKeyID: "given"})},
			want: stored{sse: string(kms), key: "given"}},
		{name: "the bucket's default, given none", recorded: "dk", opts: []WriteOption{StoredUnder(StoredSSE{})}},
		{name: "the key given, for one that records none",
			opts: []WriteOption{StoredUnder(StoredSSE{Algorithm: kms, KMSKeyID: "given"})},
			want: stored{sse: string(kms), key: "given"}},
		{name: "dual-layer, as given", recorded: "dk",
			opts: []WriteOption{StoredUnder(StoredSSE{Algorithm: dsse, KMSKeyID: "given"})},
			want: stored{sse: string(dsse), key: "given"}},
		{name: "with a Bucket Key, as given", recorded: "dk",
			opts: []WriteOption{StoredUnder(StoredSSE{Algorithm: kms, KMSKeyID: "given", BucketKey: true})},
			want: stored{sse: string(kms), key: "given", bucketKey: "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var got stored
			c := storeClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				got = stored{sse: r.Header.Get("x-amz-server-side-encryption"),
					key:       r.Header.Get("x-amz-server-side-encryption-aws-kms-key-id"),
					bucketKey: r.Header.Get("x-amz-server-side-encryption-bucket-key-enabled")}
				mu.Unlock()
				w.Header().Set("ETag", `"cargoship-test"`)
				w.WriteHeader(http.StatusOK)
			}))
			m := &Manifest{UploadID: "20261220-0123456789abcdef", Bucket: "b", Prefix: "p", Version: "2.0"}
			if tc.recorded != "" {
				m.Encryption = &EncryptionMetadata{DataKMSKeyID: tc.recorded}
			}
			if err := m.UploadToS3(context.Background(), c, true, tc.opts...); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if got != tc.want {
				t.Fatalf("stored with %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestStoredSSEOf pins how a HEAD's report becomes a StoredSSE (#2614
// review): its algorithm and Bucket Key with its key, and nothing for an
// object not under a KMS key.
func TestStoredSSEOf(t *testing.T) {
	for _, tc := range []struct {
		name string
		head s3.HeadObjectOutput
		want StoredSSE
	}{
		{name: "SSE-KMS", head: s3.HeadObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAwsKms,
			SSEKMSKeyId: aws.String("k")}, want: StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: "k"}},
		{name: "DSSE-KMS with a Bucket Key", head: s3.HeadObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAwsKmsDsse,
			SSEKMSKeyId: aws.String("k"), BucketKeyEnabled: aws.Bool(true)},
			want: StoredSSE{Algorithm: types.ServerSideEncryptionAwsKmsDsse, KMSKeyID: "k", BucketKey: true}},
		{name: "SSE-S3", head: s3.HeadObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAes256,
			BucketKeyEnabled: aws.Bool(true)}},
		{name: "none reported", head: s3.HeadObjectOutput{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := StoredSSEOf(&tc.head); got != tc.want {
				t.Fatalf("StoredSSEOf = %+v, want %+v", got, tc.want)
			}
		})
	}
}
