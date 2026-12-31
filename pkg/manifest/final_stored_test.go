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
// an upload stored goes ahead only when S3 answers that neither final
// manifest key holds one, and a HEAD that is refused or fails can't tell.
func TestStoredFinalManifest(t *testing.T) {
	plain := UploadKey("p", "u1", ManifestFileNameGZ)
	encrypted := UploadKey("p", "u1", EncryptedManifestFileNameGZ)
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &headAnswers{answers: tc.answers}
			key, err := StoredFinalManifest(context.Background(), h, "b", "p", "u1")
			if key != tc.key || !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) {
				t.Errorf("StoredFinalManifest = %q, %v; want %q, %v", key, err, tc.key, tc.err)
			}
			for _, k := range h.headed {
				if k != plain && k != encrypted {
					t.Errorf("HEADed %s, which is no final manifest key of the upload", k)
				}
			}
		})
	}
}

// TestHeadUntoldRemedy: a refused HEAD names s3:ListBucket on the bucket,
// and any other failure the wait for S3 to answer.
func TestHeadUntoldRemedy(t *testing.T) {
	got := HeadUntoldRemedy("b", &smithy.GenericAPIError{Code: "Forbidden"})
	if !strings.Contains(got, "grant s3:ListBucket on bucket b, or run from a role that has it") {
		t.Errorf("HeadUntoldRemedy(403) = %q", got)
	}
	if got := HeadUntoldRemedy("b", &smithy.GenericAPIError{Code: "SlowDown"}); strings.Contains(got, "ListBucket") {
		t.Errorf("HeadUntoldRemedy(SlowDown) = %q, want no permission named", got)
	}
}
