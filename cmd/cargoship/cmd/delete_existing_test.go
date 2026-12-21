package cmd

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// fakeLister answers ListObjectsV2 from a key->size map, a page of pageSize
// keys at a time, and records each request's prefix.
type fakeLister struct {
	objects  map[string]int64
	pageSize int
	prefixes []string
	err      error
}

func (f *fakeLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if f.err != nil {
		return nil, f.err
	}
	prefix := aws.ToString(in.Prefix)
	f.prefixes = append(f.prefixes, prefix)
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) && k > aws.ToString(in.ContinuationToken) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	limit := f.pageSize
	if in.MaxKeys != nil && int(*in.MaxKeys) < limit {
		limit = int(*in.MaxKeys)
	}
	out := &s3.ListObjectsV2Output{}
	for i, k := range keys {
		if i == limit {
			out.IsTruncated = aws.Bool(true)
			out.NextContinuationToken = aws.String(keys[i-1])
			break
		}
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k), Size: aws.Int64(f.objects[k])})
	}
	return out, nil
}

// TestExistingObjects pins #1310: delete counted, listed and reported as
// deleted every name an upload's objects may have, so a direct upload holding
// 2 objects was "9 S3 objects" and its delete freed "0 B". It now finds which
// exist: one LIST of the upload's own keys, paged, and a LIST for any key
// outside it.
func TestExistingObjects(t *testing.T) {
	f := &fakeLister{pageSize: 2, objects: map[string]int64{
		"p/uploads/u1/files/a":          10,
		"p/uploads/u1/files/b":          20,
		"p/uploads/u1/files/c":          30,
		"p/uploads/u1/manifest.json.gz": 5,
		"p/uploads/u2/files/x":          7, // another upload's object a compacted manifest names
		"p/legacy-direct-file":          3, // a key outside every upload
		"p/legacy-direct-file.bak":      1,
		"p/uploads/u3/files/z":          99, // not asked for
	}}
	keys := append(manifest.ManifestObjectKeys("p", "u1"),
		"p/uploads/u1/files/a", "p/uploads/u1/files/b", "p/uploads/u1/files/c", "p/uploads/u1/files/gone",
		"p//uploads/u1/files/a", "p/uploads/u2/files/x", "p/legacy-direct-file", "p/legacy-missing")
	got, listed, err := existingObjects(context.Background(), f, "b", "p", keys, nil)
	require.NoError(t, err)
	assert.Contains(t, listed, "p/uploads/u1/files/a")
	assert.NotContains(t, listed, "p/uploads/u3/files/z", "only the uploads it was asked about are listed")
	assert.Equal(t, existingSet{
		"p/uploads/u1/files/a": 10, "p/uploads/u1/files/b": 20, "p/uploads/u1/files/c": 30,
		"p/uploads/u1/manifest.json.gz": 5, "p/uploads/u2/files/x": 7, "p/legacy-direct-file": 3,
	}, got)
	assert.Equal(t, []string{"p/uploads/u1/manifest.json.gz"}, got.only(manifest.ManifestObjectKeys("p", "u1")))
	assert.EqualValues(t, 65, got.total([]string{"p/uploads/u1/files/a", "p/uploads/u1/files/b",
		"p/uploads/u1/files/c", "p/uploads/u1/manifest.json.gz", "p/none"}))
	assert.Contains(t, f.prefixes, "p/uploads/u1/", "an upload's keys are found by listing the upload")
	assert.Contains(t, f.prefixes, "p//uploads/u1/", "and its legacy location")
	assert.NotContains(t, f.prefixes, "p/uploads/u1/files/a", "not by a request per key")

	f.err = errors.New("AccessDenied")
	_, _, err = existingObjects(context.Background(), f, "b", "p", keys, nil)
	assert.ErrorContains(t, err, "AccessDenied")
}

// TestExistingObjects_PriorKeysByUpload: an upload's objects at their prior
// keys (#1637) are outside its own uploads/<id>/, but inside another upload
// root. They are found by one LIST of that root, not a LIST each: an upload of
// 20,000 chunks under s3://b/uploads made 20,000 requests.
func TestExistingObjects_PriorKeysByUpload(t *testing.T) {
	f := &fakeLister{pageSize: 1000, objects: map[string]int64{
		"uploads/u1/shard-0/chunk-0.tar.zst": 1,
		"uploads/u1/shard-0/chunk-1.tar.zst": 2,
		"uploads/u1/shard-1/chunk-2.tar.zst": 3,
	}}
	var keys []string
	priors := map[string][]string{}
	for _, c := range []string{"shard-0/chunk-0.tar.zst", "shard-0/chunk-1.tar.zst", "shard-1/chunk-2.tar.zst", "shard-1/chunk-3.tar.zst"} {
		keys = append(keys, "uploads/uploads/u1/"+c, "uploads/u1/"+c)
		priors["uploads/u1/"+c] = []string{"uploads/uploads/u1/" + c}
	}
	got, _, err := existingObjects(context.Background(), f, "b", "uploads", keys, priors)
	require.NoError(t, err)
	assert.Equal(t, existingSet{
		"uploads/u1/shard-0/chunk-0.tar.zst": 1, "uploads/u1/shard-0/chunk-1.tar.zst": 2, "uploads/u1/shard-1/chunk-2.tar.zst": 3,
	}, got)
	assert.Equal(t, []string{"uploads/uploads/u1/", "uploads/u1/"}, f.prefixes, "one LIST per upload root")
}

// TestExistingObjects_PriorKeysInBucketUploads: in a bucket named "uploads"
// the resolution before #1637 dropped the "uploads/" segment of a chunk's key,
// so a chunk's prior key is "<prefix>/<id>/shard-<n>/…", in no upload root.
// They are found by one LIST of "<prefix>/<id>/", not a LIST each.
func TestExistingObjects_PriorKeysInBucketUploads(t *testing.T) {
	f := &fakeLister{pageSize: 1000, objects: map[string]int64{
		"p/u1/shard-0/chunk-rebalance-0.tar.zst": 1,
		"p/u1/shard-1/chunk-rebalance-1.tar.zst": 2,
		"u2/shard-0/chunk-rebalance-0.tar.zst":   3,
	}}
	keys := []string{
		"p/uploads/u1/shard-0/chunk-rebalance-0.tar.zst", "p/u1/shard-0/chunk-rebalance-0.tar.zst",
		"p/uploads/u1/shard-1/chunk-rebalance-1.tar.zst", "p/u1/shard-1/chunk-rebalance-1.tar.zst",
		"p/uploads/u1/shard-1/chunk-rebalance-2.tar.zst", "p/u1/shard-1/chunk-rebalance-2.tar.zst",
	}
	priors := map[string][]string{}
	for i := 0; i < len(keys); i += 2 {
		priors[keys[i+1]] = []string{keys[i]}
	}
	got, _, err := existingObjects(context.Background(), f, "uploads", "p", keys, priors)
	require.NoError(t, err)
	assert.Equal(t, existingSet{"p/u1/shard-0/chunk-rebalance-0.tar.zst": 1, "p/u1/shard-1/chunk-rebalance-1.tar.zst": 2}, got)
	assert.Equal(t, []string{"p/uploads/u1/", "p/u1/"}, f.prefixes, "one LIST per upload")

	// At the bucket root, the prior key is "<id>/shard-<n>/…".
	f.prefixes = nil
	got, _, err = existingObjects(context.Background(), f, "uploads", "",
		[]string{"uploads/u2/shard-0/chunk-rebalance-0.tar.zst", "u2/shard-0/chunk-rebalance-0.tar.zst", "u2/shard-1/chunk-rebalance-1.tar.zst"},
		map[string][]string{
			"u2/shard-0/chunk-rebalance-0.tar.zst": {"uploads/u2/shard-0/chunk-rebalance-0.tar.zst"},
			"u2/shard-1/chunk-rebalance-1.tar.zst": {"uploads/u2/shard-1/chunk-rebalance-1.tar.zst"},
		})
	require.NoError(t, err)
	assert.Equal(t, existingSet{"u2/shard-0/chunk-rebalance-0.tar.zst": 3}, got)
	assert.Equal(t, []string{"uploads/u2/", "u2/"}, f.prefixes, "one LIST per upload")
}

// TestExistingObjects_OnlyPriorKeysByRoot pins #1691 item 4: a key outside
// every upload root was grouped by the root its name has the shape of
// (chunkRootOf) whether or not it was a prior key, so a direct upload's file
// before v0.31.0, recorded by its full key, named like a chunk, made delete
// page through the whole directory it is in. Only a prior key is grouped; any
// other key gets a LIST of its own.
func TestExistingObjects_OnlyPriorKeysByRoot(t *testing.T) {
	f := &fakeLister{pageSize: 2, objects: map[string]int64{
		"p/data/shard-1/chunk-notes.txt": 4,
	}}
	for _, k := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		f.objects["p/data/shard-1/"+k+".csv"] = 1 // the rest of the directory
	}
	got, _, err := existingObjects(context.Background(), f, "b", "p", []string{"p/data/shard-1/chunk-notes.txt"}, nil)
	require.NoError(t, err)
	assert.Equal(t, existingSet{"p/data/shard-1/chunk-notes.txt": 4}, got)
	assert.Equal(t, []string{"p/data/shard-1/chunk-notes.txt"}, f.prefixes, "a LIST of the key, not of its directory")
}

// TestUnlistedObjects pins #1432: what is under the upload's own prefix,
// current or legacy, and not among its keys, is found; another upload's
// objects, listed because a compacted manifest names them, are not.
func TestUnlistedObjects(t *testing.T) {
	listed := existingSet{
		"p/uploads/u1/manifest.json.gz":           1,
		"p/uploads/u1/shard-0/chunk-0.tar.zst":    1,
		"p/uploads/u1/manifest.partial.json.gz":   1,
		"p/uploads/u1/shard-0/chunk-9.tar.zst":    1,
		"p//uploads/u1/shard-1/chunk-7.tar.zst":   1,
		"p/uploads/u2/files/x":                    1, // another upload's
		"p/uploads/u10/shard-0/chunk-0.tar.zst":   1, // an ID u1 prefixes
		"p/uploads/u1/files/named-by-another.bin": 1,
	}
	keys := append(manifest.ManifestObjectKeys("p", "u1"), "p/uploads/u1/shard-0/chunk-0.tar.zst", "p/uploads/u2/files/x")
	got := unlistedObjects(listed, "p", "u1", keys)
	assert.Equal(t, []string{
		"p//uploads/u1/shard-1/chunk-7.tar.zst",
		"p/uploads/u1/files/named-by-another.bin",
		"p/uploads/u1/manifest.partial.json.gz",
		"p/uploads/u1/shard-0/chunk-9.tar.zst",
	}, got)

	other := &manifest.Manifest{UploadID: "u2", Prefix: "p", Files: []manifest.FileEntry{
		{Path: "x", S3Key: "p/uploads/u2/files/x"}, {Path: "n", S3Key: "p/uploads/u1/files/named-by-another.bin"}}}
	self := &manifest.Manifest{UploadID: "u1", Prefix: "p", Files: []manifest.FileEntry{
		{Path: "c", S3Key: "p/uploads/u1/shard-0/chunk-9.tar.zst"}}}
	free, kept, by := splitNamedByOthers(got, []*manifest.Manifest{self, other}, "p", "u1")
	assert.Equal(t, []string{"p//uploads/u1/shard-1/chunk-7.tar.zst", "p/uploads/u1/manifest.partial.json.gz",
		"p/uploads/u1/shard-0/chunk-9.tar.zst"}, free, "the upload naming its own object does not keep it")
	assert.Equal(t, []string{"p/uploads/u1/files/named-by-another.bin"}, kept)
	assert.Equal(t, []string{"u2"}, by)

	free, kept, by = splitNamedByOthers(nil, []*manifest.Manifest{other}, "p", "u1")
	assert.Empty(t, free)
	assert.Empty(t, kept)
	assert.Empty(t, by)
}

// TestMissingDataObjects: a data object is gone when it is at none of its keys
// (#1310); a chunk found at its pre-#1012 key is present. With the roots a
// partial manifest's objects are taken from, one with no key under them
// isn't looked for, and is counted apart (#2567 review, I1).
func TestMissingDataObjects(t *testing.T) {
	gone := func(m *manifest.Manifest, present existingSet) int {
		t.Helper()
		n, outside := missingDataObjects(m, "p", present, nil, nil)
		assert.Zero(t, outside, "with no roots, every object is looked for")
		return n
	}
	chunked := &manifest.Manifest{Prefix: "p", Bucket: "b", Chunks: []manifest.ChunkEntry{
		{ID: 0, S3Key: "uploads/u/shard-0/chunk-0.tar.zst"},
		{ID: 1, S3Key: "uploads/u/shard-0/chunk-1.tar.zst"},
		{ID: 2, S3Key: "uploads/u/shard-1/chunk-2.tar.zst"},
	}}
	present := existingSet{"p/uploads/u/shard-0/chunk-0.tar.zst": 1, "p//uploads/u/shard-0/chunk-1.tar.zst": 1}
	assert.Equal(t, 1, gone(chunked, present))

	direct := &manifest.Manifest{Prefix: "p", Bucket: "b", Files: []manifest.FileEntry{
		{Path: "a", S3Key: "p/uploads/u/files/a"}, {Path: "b", S3Key: "p/uploads/u/files/b"},
		{Path: "c", S3Key: "p/uploads/u/files/a", IsDuplicate: true},
	}}
	assert.Equal(t, 1, gone(direct, existingSet{"p/uploads/u/files/a": 1}))
	assert.Zero(t, gone(direct, existingSet{"p/uploads/u/files/a": 1, "p/uploads/u/files/b": 1}))

	for _, tc := range []struct {
		name          string
		roots         []string
		gone, outside int
	}{
		{"its own roots", []string{"p/uploads/u/", "p//uploads/u/"}, 1, 0},
		{"a copy's roots", []string{"p/uploads/v/", "p//uploads/v/"}, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, outside := missingDataObjects(chunked, "p", present, tc.roots, nil)
			assert.Equal(t, tc.gone, n)
			assert.Equal(t, tc.outside, outside)
		})
	}
}
