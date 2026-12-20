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
// stored under the KMS key the writer gives, or the bucket's default for "",
// whatever key the manifest records for its data (applyManifestSSE).
func TestUploadToS3_StoredUnder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded string
		opts     []WriteOption
		want     string
	}{
		{name: "the key it records, by default", recorded: "dk", want: "dk"},
		{name: "the key given, not the one it records", recorded: "dk", opts: []WriteOption{StoredUnder("given")},
			want: "given"},
		{name: "the bucket's default, given none", recorded: "dk", opts: []WriteOption{StoredUnder("")}},
		{name: "the key given, for one that records none", opts: []WriteOption{StoredUnder("given")}, want: "given"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var sse, key string
			c := storeClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				sse, key = r.Header.Get("x-amz-server-side-encryption"), r.Header.Get("x-amz-server-side-encryption-aws-kms-key-id")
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
			if tc.want == "" {
				if sse != "" || key != "" {
					t.Fatalf("stored with %q %q, want the bucket's default", sse, key)
				}
				return
			}
			if sse != string(types.ServerSideEncryptionAwsKms) || key != tc.want {
				t.Fatalf("stored with %q %q, want aws:kms %q", sse, key, tc.want)
			}
		})
	}
}
