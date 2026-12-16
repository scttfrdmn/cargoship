package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestNeedsRootedListing pins when delete's guard lists /p/uploads/ for
// the versions a release before v0.44.0 stored there (#2141): when the
// upload deleted, or a version under p, records "/p" or may have been
// written by such a release, and never at a bucket root.
func TestNeedsRootedListing(t *testing.T) {
	current := &manifest.Manifest{Version: manifest.ManifestVersion, Prefix: "p"}
	for _, tc := range []struct {
		name   string
		prefix string
		target *manifest.Manifest
		all    []*manifest.Manifest
		want   bool
	}{
		{name: "a dataset this build wrote", prefix: "p", target: current, all: []*manifest.Manifest{current}},
		{name: "no final manifest, nothing else", prefix: "p"},
		{name: "the upload records /p", prefix: "p", target: &manifest.Manifest{Version: manifest.ManifestVersion, Prefix: "/p"},
			want: true},
		{name: "the upload is format 2.2", prefix: "p", target: &manifest.Manifest{Version: "2.2", Prefix: "p"}, want: true},
		{name: "the upload records no format", prefix: "p", target: &manifest.Manifest{Prefix: "p"}, want: true},
		{name: "a version under p records /p", prefix: "p", target: current,
			all: []*manifest.Manifest{current, {Version: manifest.ManifestVersion, Prefix: "/p"}}, want: true},
		{name: "a version under p is format 2.2", prefix: "p", target: current,
			all: []*manifest.Manifest{{Version: "2.2", Prefix: "p"}}, want: true},
		{name: "at a bucket root", prefix: "", target: &manifest.Manifest{Version: "2.2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, needsRootedListing(tc.prefix, tc.target, tc.all))
		})
	}
}

// TestFinalManifestRoot pins the check of where a final manifest of an
// upload held rooted is stored (planRootedDelete, #2141): a partial
// manifest, or an object in a directory below the root, is none.
func TestFinalManifestRoot(t *testing.T) {
	const own, rooted = "p/uploads/u/", "/p/uploads/u/"
	f := &fakeLister{pageSize: 1, objects: map[string]int64{
		own + manifest.PartialManifestFileNameGZ:            1,
		own + "manifest/" + manifest.ManifestFileNameGZ:     1, // a file's object, under files/ in a direct upload
		rooted + "shard-0/chunk-0.tar.zst":                  1,
		rooted + manifest.EncryptedManifestFileNameGZ:       1,
		"/p/uploads/u2/" + manifest.ManifestFileNameGZ:      1,
		"/p/uploads/u-other/" + manifest.ManifestFileNameGZ: 1,
	}}
	at, err := finalManifestRoot(context.Background(), f, "b", []string{own})
	require.NoError(t, err)
	assert.Empty(t, at, "no final manifest directly under %s", own)
	at, err = finalManifestRoot(context.Background(), f, "b", []string{own, rooted})
	require.NoError(t, err)
	assert.Equal(t, rooted, at)

	f.err = errors.New("AccessDenied")
	_, err = finalManifestRoot(context.Background(), f, "b", []string{own})
	require.ErrorContains(t, err, "list s3://b/"+own)
}

// TestListRootedUploadIDs pins the listing of /p/uploads/ (#2141): an upload
// with a final manifest there is a final one, one with only a partial one is
// interrupted, and a listing that fails is an error.
func TestListRootedUploadIDs(t *testing.T) {
	f := &fakeLister{pageSize: 2, objects: map[string]int64{
		"/p/uploads/a/" + manifest.ManifestFileNameGZ:        1,
		"/p/uploads/a/" + manifest.PartialManifestFileNameGZ: 1,
		"/p/uploads/a/shard-0/chunk-0.tar.zst":               1,
		"/p/uploads/b/" + manifest.PartialManifestFileNameGZ: 1,
		"/p/uploads/c/shard-0/chunk-0.tar.zst":               1,
		"p/uploads/d/" + manifest.ManifestFileNameGZ:         1,
	}}
	final, interrupted, err := listRootedUploadIDs(context.Background(), f, "bucket", "p")
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, final)
	assert.Equal(t, []string{"b"}, interrupted)
	assert.Equal(t, []string{"/p/uploads/", "/p/uploads/", "/p/uploads/"}, f.prefixes, "it lists /p/uploads/ only, page by page")

	f.err = errors.New("AccessDenied")
	_, _, err = listRootedUploadIDs(context.Background(), f, "bucket", "p")
	require.Error(t, err)
	msg := rootedListingError("bucket", "/p/uploads/", "u", err).Error()
	assert.Contains(t, msg, "refusing to delete upload u: a version stored under s3://bucket//p/uploads/, where a release "+
		"before v0.44.0 stored an upload to s3://bucket//p, may build on it")
	assert.Contains(t, msg, "Allow s3:ListBucket on the prefix /p/uploads/")
	assert.Contains(t, msg, "Nothing was deleted")
}

// TestPlanRootedDelete pins what a delete adds for an upload held rooted
// (#2141): nothing for one that isn't, its rooted roots and manifest keys
// for one that is, and a refusal when path.Join cleans its prefix to the
// bucket root.
func TestPlanRootedDelete(t *testing.T) {
	ctx := context.Background()
	plan, err := planRootedDelete(ctx, &fakeLister{}, &manifest.Manifest{UploadID: "u", Prefix: "p"}, "b", "p")
	require.NoError(t, err)
	assert.Nil(t, plan, "an upload that records p")

	plan, err = planRootedDelete(ctx, &fakeLister{}, &manifest.Manifest{UploadID: "u", Prefix: "/p"}, "b", "p")
	require.NoError(t, err)
	assert.Nil(t, plan, "one that records /p with nothing under /p/uploads/u/ was moved")

	f := &fakeLister{pageSize: 10, objects: map[string]int64{"/x/y/uploads/u/files/a.txt": 1}}
	plan, err = planRootedDelete(ctx, f, &manifest.Manifest{UploadID: "u", Prefix: "/x//y"}, "b", "x//y")
	require.NoError(t, err)
	require.NotNil(t, plan)
	assert.Equal(t, []string{"/x//y/uploads/u/", "/x/y/uploads/u/"}, plan.listed())
	assert.Equal(t, []string{"x//y/uploads/u/", "x//y//uploads/u/", "/x//y/uploads/u/"}, plan.sweepRoots("x//y", "u"),
		"the objects its manifest doesn't name go from its own roots, and /x//y/uploads/u/")
	assert.Contains(t, plan.manifestKeys(), "/x//y/uploads/u/"+manifest.ManifestFileNameGZ)

	f = &fakeLister{pageSize: 10, objects: map[string]int64{"/uploads/u/files/a.txt": 1}}
	_, err = planRootedDelete(ctx, f, &manifest.Manifest{UploadID: "u", Prefix: "/x/.."}, "b", "x/..")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "A delete can't name its files there: s3://b//uploads/u/ is also where an upload to "+
		"the bucket root was stored")
	assert.Contains(t, err.Error(), "Nothing was deleted")
	// The same, as v0.43.1 stored it, with its manifest under /x/../uploads/u/.
	f.objects["/x/../uploads/u/"+manifest.ManifestFileNameGZ] = 1
	_, err = planRootedDelete(ctx, f, &manifest.Manifest{UploadID: "u", Prefix: "/x/.."}, "b", "x/..")
	require.ErrorContains(t, err, "A delete can't name its files there")
	// Once its files are removed, as the guide says, it is deleted.
	delete(f.objects, "/uploads/u/files/a.txt")
	plan, err = planRootedDelete(ctx, f, &manifest.Manifest{UploadID: "u", Prefix: "/x/.."}, "b", "x/..")
	require.NoError(t, err)
	require.NotNil(t, plan)
	assert.Equal(t, "/x/../uploads/u/", plan.own)

	var nilPlan *rootedDelete
	assert.Nil(t, nilPlan.listed())
	assert.Nil(t, nilPlan.manifestKeys())
	assert.Equal(t, uploadRoots("p", "u"), nilPlan.sweepRoots("p", "u"))
}
