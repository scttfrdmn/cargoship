package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseUnstoredKeptObjects pins the check #2438 adds before prune
// writes anything, on a version and a version written on it, as this build
// writes them. Where they are stored, in the bucket they were uploaded to or
// one they were copied to, nothing is refused; with the chunk gone, the
// refusal says it was missing before prune changed anything. A LIST that
// fails refuses too, or in a dry run is a warning, and a root prune listed
// already isn't listed again.
//
// It ran on the released v0.14.0 chunked fixture (#322), whose chunk keys
// are path-style URLs that name the bucket it uploaded to, so a copy's
// compaction named its chunk where it isn't. That fixture is below the
// format floor (#3166): its manifest is refused, with the one message.
func TestRefuseUnstoredKeptObjects(t *testing.T) {
	ctx := context.Background()
	fixture := filepath.Join("..", "..", "..", "tests", "e2e", "testdata", "archives", "v0.14.0", "chunked", "objects")
	var manifests int
	require.NoError(t, filepath.WalkDir(fixture, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, manifest.ManifestFileNameGZ) {
			return err
		}
		manifests++
		m, err := manifest.LoadManifestFromFile(path)
		assert.Nil(t, m)
		require.ErrorIs(t, err, floor.ErrBelow)
		assert.Equal(t, floor.ManifestRefusal("manifest").Error(), err.Error())
		return nil
	}))
	require.Equal(t, 1, manifests, "the fixture's manifest is read")

	const prefix, id1 = "archives", "20261214-00000000000a2438"
	chunk := id1 + "/shard-0/chunk-0.tar.zst"
	v1 := &manifest.Manifest{UploadID: id1, Bucket: "b", Prefix: prefix, Version: manifest.ManifestVersion,
		Chunks: []manifest.ChunkEntry{{S3Key: "uploads/" + chunk, FileCount: 1, FilePaths: []string{"a.txt"}, CompressedSize: 1}},
		Files:  []manifest.FileEntry{{Path: "a.txt", Size: 1, ChunkID: 0, S3Key: "uploads/" + chunk}}}
	stored := []s3types.Object{
		{Key: aws.String(prefix + "/uploads/" + id1 + "/" + manifest.ManifestFileNameGZ), Size: aws.Int64(1)},
		{Key: aws.String(prefix + "/uploads/" + chunk), Size: aws.Int64(1)},
	}
	v2 := func(bucket string) *manifest.Manifest {
		return &manifest.Manifest{UploadID: "20261215-00000000000a2438", PreviousManifestID: v1.UploadID, Prefix: prefix,
			Bucket: bucket, Version: manifest.ManifestVersion, DatasetID: v1.UploadID}
	}
	check := func(f *fakeBuckets, bucket string, known *objectListing) error {
		head := v2(bucket)
		return refuseUnstoredKeptObjects(ctx, nil, f, bucket, prefix, v1.UploadID, []*manifest.Manifest{head},
			[]string{head.UploadID}, []*manifest.Manifest{v1, head}, known)
	}
	bucketOf := func(name string, objects []s3types.Object) *fakeBuckets {
		return &fakeBuckets{objects: map[string][]s3types.Object{name: objects}, pageSize: 1000}
	}

	t.Run("in the bucket it was uploaded to", func(t *testing.T) {
		assert.NoError(t, check(bucketOf(v1.Bucket, stored), v1.Bucket, nil))
	})
	t.Run("in another bucket", func(t *testing.T) {
		assert.NoError(t, check(bucketOf("copy", stored), "copy", nil), "its keys name no bucket")
	})
	t.Run("its chunk missing", func(t *testing.T) {
		gone := slices.DeleteFunc(slices.Clone(stored), func(o s3types.Object) bool { return strings.HasSuffix(aws.ToString(o.Key), chunk) })
		require.Less(t, len(gone), len(stored))
		err := check(bucketOf(v1.Bucket, gone), v1.Bucket, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to prune: 1 kept version(s) name data objects that aren't stored, so nothing was changed")
		assert.Contains(t, err.Error(), "s3://"+v1.Bucket+"/archives/uploads/"+chunk)
		assert.Contains(t, err.Error(), "were missing before prune changed anything")
	})
	t.Run("a LIST that fails", func(t *testing.T) {
		f := bucketOf(v1.Bucket, stored)
		f.fail = errors.New("the network went away")
		err := check(f, v1.Bucket, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "whether every object the kept versions name is stored can't be told, so nothing was changed")
		assert.Contains(t, err.Error(), "the network went away")

		var warned strings.Builder
		head := v2(v1.Bucket)
		require.NoError(t, refuseUnstoredKeptObjects(ctx, &warned, f, v1.Bucket, prefix, v1.UploadID, []*manifest.Manifest{head},
			[]string{head.UploadID}, []*manifest.Manifest{v1, head}, nil), "a dry run says what it can")
		assert.Contains(t, warned.String(), "Warning: couldn't tell whether every object the kept versions name is stored")
		assert.Contains(t, warned.String(), "the network went away")
	})
	t.Run("a root listed already", func(t *testing.T) {
		f := bucketOf(v1.Bucket, stored)
		keys := []string{"archives/uploads/" + chunk}
		_, listed, err := existingObjects(ctx, f, v1.Bucket, prefix, keys, nil)
		require.NoError(t, err)
		root := v1.Bucket + "/archives/uploads/" + v1.UploadID + "/" // the fake records bucket/prefix
		require.Equal(t, []string{root}, f.listed)
		f.listed = nil
		require.NoError(t, check(f, v1.Bucket, listingOf(prefix, keys, listed)))
		assert.NotContains(t, f.listed, root, "not listed again")
	})
}

// TestKeyWithoutBucket pins the key shapes the #2443 review round 2's N2
// names: a key with the bucket a version was copied from, under its
// prefix, or with the uploads bucket at a bucket root, and none else.
func TestKeyWithoutBucket(t *testing.T) {
	for _, tc := range []struct {
		prefix, key, want string
	}{
		{"archives", "archives/src/archives/uploads/u1/shard-0/chunk-0.tar.zst", "archives/uploads/u1/shard-0/chunk-0.tar.zst"},
		{"a/b", "a/b/src/a/b/uploads/u1/shard-0/chunk-0.tar.zst", "a/b/uploads/u1/shard-0/chunk-0.tar.zst"},
		{"/p/", "p/src/p/uploads/u1/files/a.txt", "p/uploads/u1/files/a.txt"},
		{"", "uploads/uploads/u1/shard-0/chunk-0.tar.zst", "uploads/u1/shard-0/chunk-0.tar.zst"},
		{"", "uploads/u1/shard-0/chunk-0.tar.zst", ""},
		{"p", "p/uploads/u1/shard-0/chunk-0.tar.zst", ""},
		{"p", "q/src/p/uploads/u1/shard-0/chunk-0.tar.zst", ""},
		{"p", "p/src/q/uploads/u1/shard-0/chunk-0.tar.zst", ""},
		{"p", "p/src", ""},
	} {
		got, ok := keyWithoutBucket(tc.prefix, tc.key)
		assert.Equal(t, tc.want, got, "%q under %q", tc.key, tc.prefix)
		assert.Equal(t, tc.want != "", ok, "%q under %q", tc.key, tc.prefix)
	}
}

// TestRefuseUnstoredKeptObjects_ADryRunWarnsOfAFailedListOnly (the #2443
// review, N6): a dry run warns, rather than fails, only when a LIST the
// check makes fails. Any other error, here a kept version prune didn't
// list, fails it.
func TestRefuseUnstoredKeptObjects_ADryRunWarnsOfAFailedListOnly(t *testing.T) {
	ctx := context.Background()
	v1 := &manifest.Manifest{UploadID: "20261215-00000000000b2438", Bucket: "b", Prefix: "p", Version: manifest.ManifestVersion}
	f := &fakeBuckets{objects: map[string][]s3types.Object{"b": nil}, pageSize: 1000}
	var warned strings.Builder
	err := refuseUnstoredKeptObjects(ctx, &warned, f, "b", "p", v1.UploadID, []*manifest.Manifest{v1}, nil, nil, nil)
	require.Error(t, err, "a kept version it can't read fails a dry run")
	assert.Contains(t, err.Error(), "read kept version "+v1.UploadID)
	assert.Empty(t, warned.String())

	// The #2443 review round 2, N1: a LIST of the legacy root
	// "<prefix>//uploads/<id>/", which the check makes for an object not
	// found at its other keys, is a LIST too.
	key := "uploads/" + v1.UploadID + "/shard-0/chunk-0.tar.zst"
	v1.Chunks = []manifest.ChunkEntry{{S3Key: key, FileCount: 1, FilePaths: []string{"a.txt"}, CompressedSize: 1}}
	v1.Files = []manifest.FileEntry{{Path: "a.txt", Size: 1, ChunkID: 0, S3Key: key}}
	f.deniedPrefixes = map[string]bool{"b/p//uploads/" + v1.UploadID + "/": true}
	err = refuseUnstoredKeptObjects(ctx, nil, f, "b", "p", v1.UploadID, []*manifest.Manifest{v1}, nil,
		[]*manifest.Manifest{v1}, nil)
	require.Error(t, err, "a real run refuses")
	assert.Contains(t, err.Error(), "can't be told")
	require.Contains(t, f.listed, "b/p//uploads/"+v1.UploadID+"/", "the legacy root is listed, or the test tests nothing")
	require.NoError(t, refuseUnstoredKeptObjects(ctx, &warned, f, "b", "p", v1.UploadID, []*manifest.Manifest{v1}, nil,
		[]*manifest.Manifest{v1}, nil), "a dry run warns")
	assert.Contains(t, warned.String(), "Warning: couldn't tell whether every object the kept versions name is stored")
}
