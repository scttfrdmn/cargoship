package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// heldLister answers every ListObjectsV2 with one object under the prefix
// asked for, so every manifest that records "/p" and is read from p is held
// rooted (manifest.HeldRooted).
type heldLister struct{}

func (heldLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	return &s3.ListObjectsV2Output{Contents: []s3types.Object{{Key: aws.String(aws.ToString(in.Prefix) + "shard-0/chunk-0.tar.zst")}}}, nil
}

// TestRootedRefusals_NameTheBucketTheUploadWasMadeTo pins a nit of the #2139
// review of 413e2134: a refusal named the bucket it read the upload from as
// the one "a release before v0.44.0 saved for an upload to s3://b//p". For a
// copy from another bucket, the upload was made to the bucket its manifest
// records. Where its objects are is still the bucket read.
func TestRootedRefusals_NameTheBucketTheUploadWasMadeTo(t *testing.T) {
	ctx := context.Background()
	v := &manifest.Manifest{UploadID: "u-2132", Prefix: "/p", Bucket: "orig"}
	for _, tc := range []struct {
		name string
		err  func() error
	}{
		{"prune", func() error {
			return refuseRootedPrune(ctx, heldLister{}, "b", "p", "ds-2132", []*manifest.Manifest{v})
		}},
		{"build on", func() error {
			return refuseRootedChain(ctx, heldLister{}, "b", "p", []*manifest.Manifest{v}, v, syncBuildsOn)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.err()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "which a release before v0.44.0 saved for an upload to s3://orig//p,")
			assert.Contains(t, err.Error(), "and objects of it are under s3://b//p/uploads/u-2132/")
			assert.NotContains(t, err.Error(), "upload to s3://b//p")
		})
	}
	// #2141: a delete removes an upload held rooted, and refuses one only
	// when the listing of where its objects are fails.
	t.Run("delete", func(t *testing.T) {
		_, err := planRootedDelete(ctx, deniedLister{}, &manifest.Manifest{UploadID: "u-2132", Prefix: "/p", Bucket: "orig"}, "b", "p", "u-2132")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "which a release before v0.44.0 saved for an upload to s3://orig//p,")
		assert.Contains(t, err.Error(), "s3://b//p/uploads/u-2132/")
		assert.NotContains(t, err.Error(), "upload to s3://b//p")
	})

	legacy := &legacyChunksError{uploadID: "u-2132", prefix: "/p", bucket: "b", readPrefix: "p", held: true,
		chain: []*manifest.Manifest{v}}
	assert.Contains(t, legacy.Error(), "saved for an upload to s3://orig//p,")
	assert.Contains(t, legacy.chainClause(), "saved for an upload to s3://orig//p,")
	// A manifest that records no bucket was made to the bucket it is read from.
	legacy.chain = []*manifest.Manifest{{UploadID: "u-2132", Prefix: "/p"}}
	assert.Contains(t, legacy.Error(), "saved for an upload to s3://b//p,")
}

// TestLegacyChunksError_NamesAnOlderVersionAsOne pins a nit of the #2139
// review of 413e2134: the #1012 warning called the chunked version that
// records "/p" the "previous version" when it is an older member of the
// chain, which the previous version chains to.
func TestLegacyChunksError_NamesAnOlderVersionAsOne(t *testing.T) {
	older := &legacyChunksError{uploadID: "v1", prefix: "/p", bucket: "b", readPrefix: "p", held: true,
		chain: []*manifest.Manifest{{UploadID: "v2", Prefix: "p"}, {UploadID: "v1", Prefix: "/p"}}}
	msg := older.Error()
	t.Log(msg)
	assert.Contains(t, msg, "version v1, which previous version v2 chains to, records the prefix \"/p\"")
	assert.NotContains(t, msg, "previous version v1")

	newest := &legacyChunksError{uploadID: "v1", prefix: "/p", bucket: "b", readPrefix: "p", held: true,
		chain: []*manifest.Manifest{{UploadID: "v1", Prefix: "/p"}}}
	assert.Contains(t, newest.Error(), "previous version v1 records the prefix \"/p\"")
}

// TestRefuseRootedPrune_SaysWhenAPruneRuns pins N1 of the #2139 review of
// 413e2134: the refusal said no prune of the dataset could run until #2141
// is fixed, though one runs once its versions' objects are moved to the
// keys without the slash, or by a role that can list them where they are.
//
// #2594: it then said to keep the versions until #2141 is fixed. #2141
// shipped and never changed prune, so it names the ways that work: move
// each such version's objects to the keys without the slash, or delete the
// version, dry run first, newest first once a full version builds on none
// of them (TestPrune_AHeldRootedChainIsDeletedNewestFirstThenPruned).
func TestRefuseRootedPrune_SaysWhenAPruneRuns(t *testing.T) {
	err := refuseRootedPrune(context.Background(), heldLister{}, "b", "p", "ds-2132",
		[]*manifest.Manifest{{UploadID: "u-2132", Prefix: "/p"}})
	require.Error(t, err)
	t.Log(err)
	assert.NotContains(t, err.Error(), "No prune of this dataset can run")
	assert.NotContains(t, err.Error(), "issues/2141", "it doesn't send the user to wait for #2141")
	assert.NotContains(t, err.Error(), "until then")
	assert.Contains(t, err.Error(), "Nothing was deleted. Prune refuses this dataset while a version of it has objects "+
		"there, or the listing there fails. To prune it, first move the objects of each such version from there to the "+
		"same keys under s3://b/p/uploads/<id>/, or delete the version, which deletes its objects there too: "+
		"cargoship delete s3://b/p/uploads/<id> --dry-run, then without --dry-run. A delete refuses a version that a "+
		"later one builds on, so once a full version builds on none of them, delete the versions before it newest first: "+
		"the next `cargoship sync`, or `upload --incremental`, of the dataset stores one in place of a version built on "+
		"them. Then prune again")
}
