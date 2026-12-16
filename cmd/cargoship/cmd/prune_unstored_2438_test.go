package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseUnstoredKeptObjects pins the check #2438 adds before prune
// writes anything, on the released v0.14.0 chunked fixture (#322), whose
// chunk keys are path-style URLs that name the bucket it uploaded to, and a
// version written on it. Stored in another bucket, the versions read the
// chunk (#2151 resolves each key against its own version's bucket), but
// their compaction, which records the bucket prune runs in, names it where
// it isn't: refused, saying so. In the bucket its keys name it is stored,
// and nothing is refused; with the chunk gone, the refusal says it was
// missing before prune changed anything. A LIST that fails refuses too, or
// in a dry run is a warning, and a root prune listed already isn't listed
// again.
func TestRefuseUnstoredKeptObjects(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join("..", "..", "..", "tests", "e2e", "testdata", "archives", "v0.14.0", "chunked", "objects")
	var stored []s3types.Object
	var v1 *manifest.Manifest
	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		stored = append(stored, s3types.Object{Key: aws.String(key), Size: aws.Int64(1)})
		if strings.HasSuffix(key, "manifest.json.gz") {
			v1, err = manifest.LoadManifestFromFile(path)
		}
		return err
	}))
	require.NotNil(t, v1)
	require.NotEmpty(t, v1.Bucket)
	const prefix = "archives"
	chunk := v1.UploadID + "/shard-0/chunk-0.tar.zst"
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

	t.Run("in another bucket", func(t *testing.T) {
		err := check(bucketOf("copy", stored), "copy", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to prune: compacting 1 kept version(s) would name data objects at keys that aren't stored, so nothing was changed")
		assert.Contains(t, err.Error(), "compacted, version 20261215-00000000000a2438 names 1 data object(s) that aren't stored: "+
			"s3://copy/archives/"+v1.Bucket+"/archives/uploads/"+chunk)
		assert.Contains(t, err.Error(), "The versions read every object they name as they are now")
	})
	t.Run("in the bucket its keys name", func(t *testing.T) {
		assert.NoError(t, check(bucketOf(v1.Bucket, stored), v1.Bucket, nil))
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
	// The #2443 review round 2, N2: the compaction of the copy an earlier
	// release's prune stored, with V1 still listed, as that prune's refused
	// deletes left it. Nothing is left to plan for it, and its key was
	// named "missing before prune changed anything".
	t.Run("a compaction an earlier release stored", func(t *testing.T) {
		head := v2("copy")
		compacted, err := plannedCompaction(ctx, inMemoryFetch([]*manifest.Manifest{v1, head}), head, "copy", prefix, v1.UploadID)
		require.NoError(t, err)
		require.Empty(t, compacted.PreviousManifestID)
		for _, warn := range []*strings.Builder{nil, {}} {
			var w io.Writer
			if warn != nil {
				w = warn // a dry run refuses too
			}
			err = refuseUnstoredKeptObjects(ctx, w, bucketOf("copy", stored), "copy", prefix, v1.UploadID,
				[]*manifest.Manifest{compacted}, nil, []*manifest.Manifest{v1, compacted}, nil)
			require.Error(t, err)
			for _, want := range []string{
				"refusing to prune: 1 kept version(s) name data objects at keys that aren't stored, so nothing was changed",
				"s3://copy/archives/" + v1.Bucket + "/archives/uploads/" + chunk,
				"the object is stored at the key without it (s3://copy/archives/uploads/" + chunk + ")",
				"a compaction a prune before v0.54.0 stored names them",
				"manifest.json.gz.pre-compact.bak",
				// The #2443 review round 3: N1, the upgrading notes for
				// #1853 had the user move the backup elsewhere; and one
				// version is named as one.
				"beside the version, manifest.json.gz.pre-compact.bak (or the copy of it you moved elsewhere), reads them",
				"Keep the version: prune can't compact it",
			} {
				assert.Contains(t, err.Error(), want)
			}
			assert.NotContains(t, err.Error(), "missing before prune changed anything")
		}
	})
	t.Run("a root listed already", func(t *testing.T) {
		f := bucketOf(v1.Bucket, stored)
		keys := []string{"archives/uploads/" + chunk}
		_, listed, err := existingObjects(ctx, f, v1.Bucket, prefix, keys, nil)
		require.NoError(t, err)
		root := v1.Bucket + "/archives/uploads/" + v1.UploadID + "/"
		require.Equal(t, []string{root}, f.listed)
		f.listed = nil
		require.NoError(t, check(f, v1.Bucket, listingOf(prefix, keys, listed)))
		assert.NotContains(t, f.listed, root, "not listed again")
	})
}

// TestRefuseUnstoredKeptObjects_AChunkAtItsPriorKey pins a cause #2438's
// question asked after, besides another command, which the #2437 review
// found (N4), in the bucket the version was stored in. A release before
// format 2.1 recorded a chunk at a bucket root by a key with the bucket in
// it, and stored it at the key the bucket's name taken off makes; since
// #1637 a read resolves the key it records, and finds the chunk at that
// earlier key only for a manifest of a format before 2.1
// (mayBeAtPriorKey). In a bucket named "uploads", the key resolves to
// another key that isn't stored. The merged chain still knows which
// format wrote each chunk, but its compaction, encoded, is of the newest
// version's format, and names the chunk only where it isn't: prune wrote
// it, and then refused its deletes, saying another command had removed
// the chunk. It refuses before it writes anything now, saying the
// compaction would name keys that aren't stored.
func TestRefuseUnstoredKeptObjects_AChunkAtItsPriorKey(t *testing.T) {
	ctx := context.Background()
	const bucket, id1, id2 = "uploads", "20260101-0000000000002438", "20261215-0000000000002438"
	recorded := bucket + "/uploads/" + id1 + "/shard-0/chunk-0.tar.zst"
	v1 := &manifest.Manifest{UploadID: id1, Bucket: bucket, Version: "2.0",
		Chunks: []manifest.ChunkEntry{{S3Key: recorded, FileCount: 1, FilePaths: []string{"a.txt"}, CompressedSize: 1}},
		Files:  []manifest.FileEntry{{Path: "a.txt", Size: 1, ChunkID: 0, S3Key: recorded}}}
	v2 := &manifest.Manifest{UploadID: id2, PreviousManifestID: id1, Bucket: bucket, Version: manifest.ManifestVersion, DatasetID: id1}
	stored := "uploads/" + id1 + "/shard-0/chunk-0.tar.zst"
	f := &fakeBuckets{objects: map[string][]s3types.Object{bucket: {{Key: aws.String(stored), Size: aws.Int64(1)}}}, pageSize: 1000}
	all := []*manifest.Manifest{v1, v2}

	missing, err := keptObjectsMissing(ctx, f, bucket, "", []*manifest.Manifest{v2}, all)
	require.NoError(t, err)
	require.Empty(t, missing, "the versions as they are read the chunk at its earlier key, or the test tests nothing")

	err = refuseUnstoredKeptObjects(ctx, nil, f, bucket, "", id1, []*manifest.Manifest{v2}, []string{id2}, all, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to prune: compacting 1 kept version(s) would name data objects at keys that aren't stored, so nothing was changed")
	assert.Contains(t, err.Error(), "compacted, version "+id2)
	assert.NotContains(t, err.Error(), "s3://"+bucket+"/"+stored, "it is stored")
	assert.Contains(t, err.Error(), "one a release before format 2.1 recorded at a bucket root")

	// The #2443 review, N2: with v2's own chunk missing too, both causes are
	// named, so the run after it is stored again isn't a second surprise.
	own := "uploads/" + id2 + "/shard-0/chunk-0.tar.zst"
	v2.Chunks = []manifest.ChunkEntry{{S3Key: own, FileCount: 1, FilePaths: []string{"b.txt"}, CompressedSize: 1}}
	v2.Files = []manifest.FileEntry{{Path: "b.txt", Size: 1, ChunkID: 0, S3Key: own}}
	err = refuseUnstoredKeptObjects(ctx, nil, f, bucket, "", id1, []*manifest.Manifest{v2}, []string{id2}, all, nil)
	require.Error(t, err)
	for _, want := range []string{
		"refusing to prune: 1 kept version(s) name data objects that aren't stored, so nothing was changed",
		"version " + id2 + " names 1 data object(s) that aren't stored: s3://" + bucket + "/" + own + ".",
		"were missing before prune changed anything",
		"Once they are stored, compacting 1 kept version(s) would still name data objects at keys that aren't stored",
		"compacted, version " + id2 + " names 1 data object(s) that aren't stored: s3://" + bucket + "/" + recorded + ".",
	} {
		assert.Contains(t, err.Error(), want)
	}

	// The #2443 review round 2, N2: the same compaction stored by an
	// earlier release, v1 still listed. Its own chunk is missing, and v1's
	// is named where the compaction recorded it: each cause is named.
	compacted, err := plannedCompaction(ctx, inMemoryFetch(all), v2, bucket, "", id1)
	require.NoError(t, err)
	err = refuseUnstoredKeptObjects(ctx, nil, f, bucket, "", id1, []*manifest.Manifest{compacted}, nil,
		[]*manifest.Manifest{v1, compacted}, nil)
	require.Error(t, err)
	missingBefore, earlier, _ := strings.Cut(err.Error(), "These keys aren't stored either:")
	assert.Contains(t, missingBefore, "refusing to prune: 1 kept version(s) name data objects that aren't stored, so nothing was changed")
	assert.Contains(t, missingBefore, "s3://"+bucket+"/"+own+".")
	assert.NotContains(t, missingBefore, recorded)
	assert.Contains(t, missingBefore, "were missing before prune changed anything")
	assert.Contains(t, earlier, "s3://"+bucket+"/"+recorded+".")
	assert.Contains(t, earlier, "the object is stored at the key without it (s3://"+bucket+"/"+stored+")")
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

// TestRefuseUnstoredKeptObjects_EachCauseNamesItsOwnRemedy pins the #2443
// review round 3's N2 and its plural. With no object missing, two
// compactions an earlier release stored that name keys with the bucket in
// them, and a compaction this run plans that would name a key that isn't
// stored, the refusal named the earlier compactions' cause, whose remedy is
// to copy each backup back, and then said "Once they are stored,
// compacting …", a remedy for objects that are missing, which none were.
// It also said "the version" of two. Each cause now names its own remedy,
// and several versions are named as several.
func TestRefuseUnstoredKeptObjects_EachCauseNamesItsOwnRemedy(t *testing.T) {
	ctx := context.Background()
	const bucket = "uploads"
	// root is a version a release before format 2.1 recorded at the root of
	// a bucket named uploads: its chunk key has the bucket in it, and the
	// chunk is stored at the key without it, which a read finds.
	root := func(id string) (*manifest.Manifest, string, string) {
		recorded := bucket + "/uploads/" + id + "/shard-0/chunk-0.tar.zst"
		return &manifest.Manifest{UploadID: id, Bucket: bucket, Version: "2.0",
				Chunks: []manifest.ChunkEntry{{S3Key: recorded, FileCount: 1, FilePaths: []string{"a.txt"}, CompressedSize: 1}},
				Files:  []manifest.FileEntry{{Path: "a.txt", Size: 1, ChunkID: 0, S3Key: recorded}}}, recorded,
			"uploads/" + id + "/shard-0/chunk-0.tar.zst"
	}
	over := func(id string, parent *manifest.Manifest) *manifest.Manifest {
		return &manifest.Manifest{UploadID: id, PreviousManifestID: parent.UploadID, Bucket: bucket,
			Version: manifest.ManifestVersion, DatasetID: parent.UploadID}
	}
	var objects []s3types.Object
	var all, keep []*manifest.Manifest
	var earlierKeys []string
	// Two compactions an earlier release's prune stored, each beside the
	// root it merged, which the refused deletes left.
	for _, ids := range [][2]string{{"20260101-000000000001a438", "20261201-000000000001a438"},
		{"20260101-000000000002a438", "20261201-000000000002a438"}} {
		v1, recorded, stored := root(ids[0])
		v2 := over(ids[1], v1)
		compacted, err := plannedCompaction(ctx, inMemoryFetch([]*manifest.Manifest{v1, v2}), v2, bucket, "", v1.UploadID)
		require.NoError(t, err)
		objects = append(objects, s3types.Object{Key: aws.String(stored), Size: aws.Int64(1)})
		all, keep = append(all, v1, compacted), append(keep, compacted)
		earlierKeys = append(earlierKeys, recorded)
	}
	// And one this run compacts.
	v3, planned, stored := root("20260101-000000000003a438")
	v4 := over("20261215-000000000003a438", v3)
	objects = append(objects, s3types.Object{Key: aws.String(stored), Size: aws.Int64(1)})
	all, keep = append(all, v3, v4), append(keep, v4)
	f := &fakeBuckets{objects: map[string][]s3types.Object{bucket: objects}, pageSize: 1000}

	err := refuseUnstoredKeptObjects(ctx, nil, f, bucket, "", v3.UploadID, keep, []string{v4.UploadID}, all, nil)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "refusing to prune: 2 kept version(s) name data objects at keys that aren't stored")
	assert.NotContains(t, msg, "missing before prune changed anything", "no object is missing")
	assert.NotContains(t, msg, "Once they are stored", "nothing is to be stored")
	earlier, compaction, ok := strings.Cut(msg, "Compacting 1 kept version(s) would also name data objects at keys "+
		"that aren't stored:")
	require.True(t, ok, "the planned compaction is its own cause: %s", msg)
	for _, k := range earlierKeys {
		assert.Contains(t, earlier, "s3://"+bucket+"/"+k+".")
		assert.NotContains(t, compaction, k)
	}
	assert.Contains(t, earlier, "beside each version, manifest.json.gz.pre-compact.bak (or the copy of it you moved "+
		"elsewhere), reads them")
	assert.Contains(t, earlier, "Keep these versions: prune can't compact them")
	assert.NotContains(t, earlier, planned)
	assert.Contains(t, compaction, "compacted, version "+v4.UploadID+" names 1 data object(s) that aren't stored: s3://"+
		bucket+"/"+planned+".")
	assert.Contains(t, compaction, "Keep these versions: prune can't compact them (https://github.com/scttfrdmn/cargoship/issues/2438)")

	// With v4's own chunk missing too, "once they are stored" follows the
	// missing objects it is the remedy for, and the earlier compactions'
	// cause comes after, with its own.
	own := "uploads/" + v4.UploadID + "/shard-0/chunk-0.tar.zst"
	v4.Chunks = []manifest.ChunkEntry{{S3Key: own, FileCount: 1, FilePaths: []string{"b.txt"}, CompressedSize: 1}}
	v4.Files = []manifest.FileEntry{{Path: "b.txt", Size: 1, ChunkID: 0, S3Key: own}}
	err = refuseUnstoredKeptObjects(ctx, nil, f, bucket, "", v3.UploadID, keep, []string{v4.UploadID}, all, nil)
	require.Error(t, err)
	msg = err.Error()
	gone, rest, ok := strings.Cut(msg, "\nOnce they are stored, compacting 1 kept version(s) would still name data "+
		"objects at keys that aren't stored:")
	require.True(t, ok, "the planned compaction's cause follows the missing objects': %s", msg)
	assert.Contains(t, gone, "s3://"+bucket+"/"+own+".")
	assert.Contains(t, gone, "were missing before prune changed anything")
	planned2, earlier, ok := strings.Cut(rest, "These keys aren't stored either:")
	require.True(t, ok, "the earlier compactions' cause comes last: %s", msg)
	assert.Contains(t, planned2, planned)
	assert.NotContains(t, planned2, "pre-compact.bak")
	for _, k := range earlierKeys {
		assert.Contains(t, earlier, "s3://"+bucket+"/"+k+".")
	}
	assert.Contains(t, earlier, "Keep these versions: prune can't compact them")
	assert.NotContains(t, earlier, "Once they are stored")
}
