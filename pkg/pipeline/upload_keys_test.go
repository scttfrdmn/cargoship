package pipeline

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// headKeys is a HeadObject fake holding exactly the given keys.
type headKeys map[string]bool

func (h headKeys) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if h[aws.ToString(in.Key)] {
		return &s3.HeadObjectOutput{}, nil
	}
	return nil, &types.NotFound{}
}

// TestRefuseCompletedResume_FindsEveryManifestLocation pins #1012's pipeline side.
// The #904 guard built "%s/uploads/…" from the prefix as given, so at a bucket
// root it looked for "/uploads/<id>/…" and missed a manifest written at
// "uploads/<id>/…" (the location since #1012): a completed root upload could be
// resumed and overwritten. It must find the manifest at every key it may have;
// #3167: the location before #1012 is no longer one.
func TestRefuseCompletedResume_FindsEveryManifestLocation(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ name, prefix, key string }{
		{"bucket root", "", "uploads/u/manifest.json.gz"},
		{"bucket root, uncompressed", "", "uploads/u/manifest.json"},
		{"prefix", "p", "p/uploads/u/manifest.encrypted.json.gz"},
		{"prefix, encrypted and uncompressed", "p", "p/uploads/u/manifest.encrypted.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := refuseCompletedResume(ctx, headKeys{tc.key: true}, "b", tc.prefix, "u")
			require.Error(t, err, "a manifest at %q must block the resume", tc.key)
			assert.Contains(t, err.Error(), "already completed")
		})
	}
	require.NoError(t, refuseCompletedResume(ctx, headKeys{}, "b", "", "u"))
}

// TestPartialManifestKeys_NormalizedPrefix: the partial manifest is written where
// readers look first, "uploads/<id>/…" at a bucket root, not "/uploads/<id>/…".
func TestPartialManifestKeys_NormalizedPrefix(t *testing.T) {
	for _, tc := range []struct{ prefix, want string }{
		{"", "uploads/u/manifest.partial.json.gz"},
		{"p", "p/uploads/u/manifest.partial.json.gz"},
		{"p/", "p/uploads/u/manifest.partial.json.gz"},
	} {
		p := &Pipeline{config: &PipelineConfig{S3Prefix: tc.prefix, UploadID: "u"}}
		assert.Equal(t, tc.want, p.partialManifestKeys()[0], "prefix %q", tc.prefix)
	}
}
