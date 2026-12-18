package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// fullListingFails2549 lists as its fakeLister2298 does, but fails each
// listing with no MaxKeys, as finalManifestUnder's is, which the probe's
// listing of one key (rootHoldingObjects) isn't.
type fullListingFails2549 struct{ *fakeLister2298 }

func (f fullListingFails2549) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input,
	opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if in.MaxKeys == nil {
		return nil, &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	}
	return f.fakeLister2298.ListObjectsV2(ctx, in, opts...)
}

// TestRootedOrphanError_AManifestListingThatFails pins N1 of #2549 (#2529
// review, round 3). Objects of an upload with no manifest under the prefix
// are under its rooted root, and the listing that would find its final
// manifest there failed. The refusal said the upload "has no manifest" and
// named the removal by hand, key by key, of an upload that may be complete.
// It says whether its manifest is there can't be told, and to run delete
// again; nothing was deleted either way.
func TestRootedOrphanError_AManifestListingThatFails(t *testing.T) {
	ctx := context.Background()
	const root = "/p/uploads/u/"
	f := newFakeLister2298(root + "shard-0/chunk-0.tar.zst")

	err := rootedOrphanError(ctx, fullListingFails2549{f}, "b", "p", "u", root, nil)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "refusing to delete upload u: objects of it are under s3://b/"+root+", where a release "+
		"before v0.52.0 stored an upload to s3://b//p, and whether its manifest is there too can't be told: list "+
		"s3://b/"+root+": ")
	assert.Contains(t, msg, "SlowDown")
	assert.Contains(t, msg, "Nothing was deleted. Fix the listing (permissions, throttling), and run delete again")
	assert.NotContains(t, msg, "it has no manifest")
	assert.NotContains(t, msg, "To remove them by hand")
	assert.NotContains(t, msg, pipeline.StrayPrefixRemovalGuide)

	// The listing that works and finds none is the refusal it was.
	err = rootedOrphanError(ctx, f, "b", "p", "u", root, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to delete upload u: it has no manifest, and objects of it are under s3://b/"+
		root)
	assert.Contains(t, err.Error(), pipeline.StrayPrefixRemovalGuide)
}
