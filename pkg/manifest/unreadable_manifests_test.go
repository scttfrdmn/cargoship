package manifest

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestUnreadableManifestsError(t *testing.T) {
	var ms []UnreadableManifest
	for i := range 7 {
		ms = append(ms, UnreadableManifest{UploadID: fmt.Sprintf("u-%d", i), Err: fmt.Errorf("read %d failed", i)})
	}
	ms[6].Err = fmt.Errorf("wrapped: %w", &types.NoSuchKey{})
	err := error(&UnreadableManifestsError{Bucket: "b", ListPrefix: "p/uploads/", Manifests: ms})

	msg := err.Error()
	for _, want := range []string{"7 manifest(s)", "s3://b/p/uploads/", "u-0 (read 0 failed)", "u-4", "and 2 more"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "u-5") {
		t.Errorf("message %q should name at most five uploads", msg)
	}
	var nsk *types.NoSuchKey
	if !errors.As(err, &nsk) {
		t.Error("errors.As must see the underlying errors")
	}
}
