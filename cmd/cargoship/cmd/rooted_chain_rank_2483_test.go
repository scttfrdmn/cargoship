package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rankLister2483 answers a listing of a prefix in fail with its error, and
// one of a prefix in stored with an object.
type rankLister2483 struct {
	fail   map[string]error
	stored map[string]bool
}

func (f rankLister2483) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input,
	_ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	p := aws.ToString(in.Prefix)
	if err := f.fail[p]; err != nil {
		return nil, err
	}
	if f.stored[p] {
		return &s3.ListObjectsV2Output{Contents: []types.Object{{Key: aws.String(p + "manifest.json.gz")}}}, nil
	}
	return &s3.ListObjectsV2Output{}, nil
}

// TestRefuseRootedChain_NamesAVersionHeldRootedBeforeOneWhoseListingFailed
// pins #2483's review, I2: of a chain whose newest version's listing under
// /p/uploads/<id>/ fails, and whose older one is held rooted, it names the
// older one, for which a full version is stored, not the failure, which is
// refused. A failure S3's refusal makes comes before one it doesn't.
func TestRefuseRootedChain_NamesAVersionHeldRootedBeforeOneWhoseListingFailed(t *testing.T) {
	slow := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	for _, tc := range []struct {
		name   string
		older  map[string]error // the listing of v1's root fails with this, or v1 is held rooted
		want   string
		listed bool
	}{
		{name: "the older one held rooted", want: "v1"},
		{name: "the older one's listing denied", older: map[string]error{"/p/uploads/v1/": denied}, want: "v1", listed: true},
		{name: "both throttled", older: map[string]error{"/p/uploads/v1/": slow}, want: "v2", listed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := rankLister2483{fail: map[string]error{"/p/uploads/v2/": slow}, stored: map[string]bool{"/p/uploads/v1/": true}}
			for k, v := range tc.older {
				f.fail[k] = v
			}
			v2 := &manifest.Manifest{UploadID: "v2", Prefix: "/p", PreviousManifestID: "v1"}
			v1 := &manifest.Manifest{UploadID: "v1", Prefix: "/p"}
			err := refuseRootedChain(context.Background(), f, "b", "p", []*manifest.Manifest{v2, v1}, v2, syncBuildsOn)
			var rooted *rootedChainError
			require.ErrorAs(t, err, &rooted)
			assert.Equal(t, tc.want, rooted.uploadID)
			assert.Equal(t, tc.listed, rooted.listErr != nil)
		})
	}
}
