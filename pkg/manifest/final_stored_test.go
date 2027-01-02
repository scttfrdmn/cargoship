package manifest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// headAnswers answers a HEAD of each key with its error, nil for a stored
// object, and NoSuchKey for any key it doesn't hold. It records the keys
// HEADed.
type headAnswers struct {
	answers map[string]error
	headed  []string
}

func (h *headAnswers) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	key := *in.Key
	h.headed = append(h.headed, key)
	err, ok := h.answers[key]
	if !ok {
		return nil, &types.NoSuchKey{}
	}
	if err != nil {
		return nil, err
	}
	return &s3.HeadObjectOutput{}, nil
}

// TestStoredFinalManifest pins the rule of #3137: a delete of what a run of
// an upload stored goes ahead only when S3 answers that no final manifest
// key holds one, and a HEAD that is refused or fails can't tell. #3155
// review, round 2: every key a final manifest may have, as a resume's check
// of a completed upload HEADs, so one stored only uncompressed is found
// too. #3167: p//uploads/, the location before #1012, is no longer one.
func TestStoredFinalManifest(t *testing.T) {
	plain := UploadKey("p", "u1", ManifestFileNameGZ)
	encrypted := UploadKey("p", "u1", EncryptedManifestFileNameGZ)
	uncompressed := UploadKey("p", "u1", ManifestFileName)
	uncompressedEncrypted := UploadKey("p", "u1", EncryptedManifestFileName)
	keys := map[string]bool{}
	for _, k := range ManifestObjectKeys("p", "u1") {
		keys[k] = true
	}
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	slow := &smithy.GenericAPIError{Code: "SlowDown", Message: "slow down"}
	for _, tc := range []struct {
		name    string
		answers map[string]error
		key     string
		err     error
	}{
		{"neither is stored", nil, "", nil},
		{"the plaintext one is stored", map[string]error{plain: nil}, plain, nil},
		{"the encrypted one is stored", map[string]error{encrypted: nil}, encrypted, nil},
		{"the first HEAD is refused", map[string]error{plain: denied}, plain, denied},
		{"the second HEAD fails", map[string]error{encrypted: slow}, encrypted, slow},
		{"a 404 is no manifest", map[string]error{plain: &smithy.GenericAPIError{Code: "NotFound"}}, "", nil},
		{"one stored only uncompressed", map[string]error{uncompressed: nil}, uncompressed, nil},
		{"an encrypted one stored only so", map[string]error{uncompressedEncrypted: nil}, uncompressedEncrypted, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &headAnswers{answers: tc.answers}
			key, err := StoredFinalManifest(context.Background(), h, "b", "p", "u1")
			if key != tc.key || !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) {
				t.Errorf("StoredFinalManifest = %q, %v; want %q, %v", key, err, tc.key, tc.err)
			}
			for _, k := range h.headed {
				if !keys[k] {
					t.Errorf("HEADed %s, which is no final manifest key of the upload", k)
				}
			}
			if tc.key == "" && len(h.headed) != len(keys) {
				t.Errorf("HEADed %d keys, want all %d a final manifest may have", len(h.headed), len(keys))
			}
		})
	}
}

// TestHeadUntoldRemedy pins #3155 review, round 2: a 403 to a HEAD names
// s3:GetObject as well as s3:ListBucket, since a role with s3:ListBucket and
// without s3:GetObject, or one a bucket policy denies it, is refused every
// HEAD, and was told to grant the s3:ListBucket it had. Only a failure in
// passing (a 5xx, a throttle, a timeout) says to wait; any other answer,
// which S3 gives each time, says to fix what it says.
func TestHeadUntoldRemedy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		want     []string
		dontWant []string
	}{
		{"refused", &smithy.GenericAPIError{Code: "Forbidden"},
			[]string{"grant s3:GetObject and s3:ListBucket on bucket b, or run from a role that has them",
				"a bucket policy denies it"}, []string{"wait"}},
		{"throttled", &smithy.GenericAPIError{Code: "SlowDown"}, []string{"wait until S3 answers"},
			[]string{"ListBucket", "GetObject"}},
		{"timed out", context.DeadlineExceeded, []string{"wait until S3 answers"}, nil},
		{"a permanent answer", &smithy.GenericAPIError{Code: "PermanentRedirect"}, []string{"fix what it says first"},
			[]string{"wait", "ListBucket"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := HeadUntoldRemedy("b", tc.err)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("HeadUntoldRemedy(%v) = %q, want %q in it", tc.err, got, w)
				}
			}
			for _, w := range tc.dontWant {
				if strings.Contains(got, w) {
					t.Errorf("HeadUntoldRemedy(%v) = %q, want no %q in it", tc.err, got, w)
				}
			}
		})
	}
}
