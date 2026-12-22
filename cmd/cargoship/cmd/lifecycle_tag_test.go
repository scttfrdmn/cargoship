package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// fakeTagging is an in-memory object-tag store.
type fakeTagging struct {
	mu      sync.Mutex
	tags    map[string]map[string]string // key -> tags; absent = no such object
	puts    []string
	putErrs map[string]error
	getErrs map[string]error
	lists   int // ListObjectsV2 requests
}

func (f *fakeTagging) GetObjectTagging(_ context.Context, in *s3.GetObjectTaggingInput, _ ...func(*s3.Options)) (*s3.GetObjectTaggingOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.getErrs[aws.ToString(in.Key)]; err != nil {
		return nil, err
	}
	cur, ok := f.tags[aws.ToString(in.Key)]
	if !ok {
		return nil, &s3types.NoSuchKey{}
	}
	out := &s3.GetObjectTaggingOutput{}
	keys := make([]string, 0, len(cur))
	for k := range cur {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out.TagSet = append(out.TagSet, s3types.Tag{Key: aws.String(k), Value: aws.String(cur[k])})
	}
	return out, nil
}

func (f *fakeTagging) PutObjectTagging(_ context.Context, in *s3.PutObjectTaggingInput, _ ...func(*s3.Options)) (*s3.PutObjectTaggingOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := aws.ToString(in.Key)
	f.puts = append(f.puts, k)
	if err := f.putErrs[k]; err != nil {
		return nil, err
	}
	set := map[string]string{}
	for _, t := range in.Tagging.TagSet {
		set[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	f.tags[k] = set
	return &s3.PutObjectTaggingOutput{}, nil
}

// ListObjectsV2 lists the objects f holds under the prefix, in key order,
// and, with a delimiter, the common prefixes of those past it, as S3 does.
func (f *fakeTagging) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	out := &s3.ListObjectsV2Output{}
	prefix, delim := aws.ToString(in.Prefix), aws.ToString(in.Delimiter)
	keys := make([]string, 0, len(f.tags))
	for k := range f.tags {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	common := map[string]bool{}
	for _, k := range keys {
		if i := strings.Index(k[len(prefix):], delim); delim != "" && i >= 0 {
			if cp := k[:len(prefix)+i+len(delim)]; !common[cp] {
				common[cp] = true
				out.CommonPrefixes = append(out.CommonPrefixes, s3types.CommonPrefix{Prefix: aws.String(cp)})
			}
			continue
		}
		out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k)})
	}
	return out, nil
}

func TestAddChunkTag(t *testing.T) {
	chunk := map[string]string{lifecycle.ChunkTagKey: lifecycle.ChunkTagValue}
	for _, tc := range []struct {
		name        string
		have        map[string]string
		dryRun      bool
		wantAlready bool
		wantPut     bool
		want        map[string]string
	}{
		{name: "untagged", have: map[string]string{}, wantPut: true, want: chunk},
		{name: "other tags are kept", have: map[string]string{"team": "genomics"}, wantPut: true,
			want: map[string]string{"team": "genomics", lifecycle.ChunkTagKey: lifecycle.ChunkTagValue}},
		{name: "already tagged", have: map[string]string{"team": "x", lifecycle.ChunkTagKey: lifecycle.ChunkTagValue},
			wantAlready: true, want: map[string]string{"team": "x", lifecycle.ChunkTagKey: lifecycle.ChunkTagValue}},
		{name: "a stale value is replaced", have: map[string]string{lifecycle.ChunkTagKey: "old"}, wantPut: true, want: chunk},
		{name: "dry run writes nothing", have: map[string]string{"team": "x"}, dryRun: true, want: map[string]string{"team": "x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeTagging{tags: map[string]map[string]string{"k": tc.have}}
			already, err := addChunkTag(context.Background(), f, "b", "k", tc.dryRun)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAlready, already)
			assert.Equal(t, tc.wantPut, len(f.puts) == 1, "puts: %v", f.puts)
			assert.Equal(t, tc.want, f.tags["k"])
		})
	}

	t.Run("a missing object is an error", func(t *testing.T) {
		_, err := addChunkTag(context.Background(), &fakeTagging{tags: map[string]map[string]string{}}, "b", "gone", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read tags")
	})
	t.Run("a refused write is an error", func(t *testing.T) {
		f := &fakeTagging{tags: map[string]map[string]string{"k": {}}, putErrs: map[string]error{"k": errors.New("AccessDenied")}}
		_, err := addChunkTag(context.Background(), f, "b", "k", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "write tags")
	})
}

func TestDataObjectKeys(t *testing.T) {
	ms := []*manifest.Manifest{
		{UploadID: "u1", Bucket: "b", Prefix: "p",
			Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}, {S3Key: "p/uploads/u1/shard-1/chunk-1.tar.zst"}},
			Files: []manifest.FileEntry{
				{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}, // packed: same object as its chunk
				{S3Key: ""}, // not uploaded
			}},
		{UploadID: "u2", Bucket: "b", Prefix: "p",
			Files: []manifest.FileEntry{
				{S3Key: "p/uploads/u2/files/a.txt"},
				{S3Key: "p/uploads/u2/files/manifest.json.gz"}, // a user file of that name is data
				{S3Key: "uploads/u2/manifest.json.gz"},         // a manifest is never data
				{S3Key: "uploads/u2/manifest.encrypted.json.gz"},
			}},
	}
	assert.Equal(t, []string{
		"p/uploads/u1/shard-0/chunk-0.tar.zst",
		"p/uploads/u1/shard-1/chunk-1.tar.zst",
		"p/uploads/u2/files/a.txt",
		"p/uploads/u2/files/manifest.json.gz",
	}, keysOfObjects(dataObjectKeys(ms, "p")))

	// Read from where the archive was moved to, not where it was written.
	assert.Equal(t, []string{
		"moved/x/uploads/u1/shard-0/chunk-0.tar.zst",
		"moved/x/uploads/u1/shard-1/chunk-1.tar.zst",
	}, keysOfObjects(dataObjectKeys(ms[:1], "moved/x")))

	// #1637: each object's other keys come with it, in the order restore
	// tries them, and its pre-#1012 twin is named; a manifest-shaped one never
	// does. Only a chunk balance made has a prior key.
	under := []*manifest.Manifest{{UploadID: "u3", Bucket: "b", Prefix: "uploads",
		Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u3/shard-0/chunk-rebalance-0.tar.zst"}, {S3Key: "uploads/u3/shard-0/chunk-1.tar.zst"}}}}
	assert.Equal(t, []dataObject{
		{key: "uploads/uploads/u3/shard-0/chunk-1.tar.zst",
			alts: []string{"uploads//uploads/u3/shard-0/chunk-1.tar.zst"},
			twin: "uploads//uploads/u3/shard-0/chunk-1.tar.zst", by: []string{"u3"}},
		{key: "uploads/uploads/u3/shard-0/chunk-rebalance-0.tar.zst",
			alts: []string{"uploads//uploads/u3/shard-0/chunk-rebalance-0.tar.zst", "uploads/u3/shard-0/chunk-rebalance-0.tar.zst"},
			twin: "uploads//uploads/u3/shard-0/chunk-rebalance-0.tar.zst", by: []string{"u3"},
			prior: "uploads/u3/shard-0/chunk-rebalance-0.tar.zst"},
	}, dataObjectKeys(under, "uploads"))
}

// keysOfObjects returns the keys of objects, in order.
func keysOfObjects(objects []dataObject) []string {
	keys := make([]string, len(objects))
	for i, o := range objects {
		keys[i] = o.key
	}
	return keys
}

// objectsAt returns a data object at each of keys, with no other keys.
func objectsAt(keys ...string) []dataObject {
	objects := make([]dataObject, len(keys))
	for i, k := range keys {
		objects[i] = dataObject{key: k}
	}
	return objects
}

// TestTagDataObject: an object NotFound at its key is tagged at the first of
// its other keys that holds it (#1637), past one that fails otherwise. A miss
// at every key is its key's error, unless another key failed otherwise.
func TestTagDataObject(t *testing.T) {
	slowDown := errors.New("SlowDown")
	t.Run("tagged where it is", func(t *testing.T) {
		f := &fakeTagging{tags: map[string]map[string]string{"third": {}}, getErrs: map[string]error{"second": slowDown}}
		already, err := tagDataObject(context.Background(), f, manifest.NewStoredUploads(f, "b"), "b", dataObject{key: "first", alts: []string{"second", "third"}}, false)
		require.NoError(t, err)
		assert.False(t, already)
		assert.Equal(t, []string{"third"}, f.puts)
		assert.Equal(t, lifecycle.ChunkTagValue, f.tags["third"][lifecycle.ChunkTagKey])
	})
	t.Run("nowhere", func(t *testing.T) {
		f := &fakeTagging{tags: map[string]map[string]string{}}
		_, err := tagDataObject(context.Background(), f, manifest.NewStoredUploads(f, "b"), "b", dataObject{key: "first", alts: []string{"second"}}, false)
		require.Error(t, err)
		assert.True(t, manifest.IsNotFound(err), "a miss at every key is a NotFound: %v", err)
	})
	t.Run("nowhere, and another key failed otherwise", func(t *testing.T) {
		f := &fakeTagging{tags: map[string]map[string]string{}, getErrs: map[string]error{"second": slowDown}}
		_, err := tagDataObject(context.Background(), f, manifest.NewStoredUploads(f, "b"), "b", dataObject{key: "first", alts: []string{"second", "third"}}, false)
		require.ErrorIs(t, err, slowDown)
		assert.Contains(t, err.Error(), "second")
	})
	// S3 answers a request for a missing key 403, not 404, to a caller
	// without s3:ListBucket (#1637).
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	t.Run("denied where it is missing", func(t *testing.T) {
		f := &fakeTagging{tags: map[string]map[string]string{"third": {}}, getErrs: map[string]error{"first": denied, "second": denied}}
		_, err := tagDataObject(context.Background(), f, manifest.NewStoredUploads(f, "b"), "b", dataObject{key: "first", alts: []string{"second", "third"}}, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"third"}, f.puts)
	})
	t.Run("denied writing the tags where it is", func(t *testing.T) {
		f := &fakeTagging{tags: map[string]map[string]string{"first": {}, "second": {}}, putErrs: map[string]error{"first": denied}}
		_, err := tagDataObject(context.Background(), f, manifest.NewStoredUploads(f, "b"), "b", dataObject{key: "first", alts: []string{"second"}}, false)
		require.ErrorIs(t, err, denied)
		assert.Equal(t, []string{"first"}, f.puts, "an object found at its key is tagged there or not at all")
	})
	// The same upload copied to the bucket root stores its chunks at the
	// prior keys of the original's: an object found at one of them is the
	// copy's, and tagging it would put it under the original's lifecycle.
	t.Run("not at a prior key another upload is stored at", func(t *testing.T) {
		const key, prior = "uploads/uploads/u/shard-0/chunk-rebalance-0.tar.zst", "uploads/u/shard-0/chunk-rebalance-0.tar.zst"
		f := &fakeTagging{tags: map[string]map[string]string{prior: {}, "uploads/u/" + manifest.ManifestFileNameGZ: {}}}
		_, err := tagDataObject(context.Background(), f, manifest.NewStoredUploads(f, "b"), "b", dataObject{key: key, alts: []string{prior}}, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "may be another upload's")
		assert.Contains(t, err.Error(), prior)
		assert.Empty(t, f.puts, "nothing is tagged")
	})
	t.Run("at a prior key no upload is stored at", func(t *testing.T) {
		const key, prior = "uploads/uploads/u/shard-0/chunk-rebalance-0.tar.zst", "uploads/u/shard-0/chunk-rebalance-0.tar.zst"
		f := &fakeTagging{tags: map[string]map[string]string{prior: {}}}
		_, err := tagDataObject(context.Background(), f, manifest.NewStoredUploads(f, "b"), "b", dataObject{key: key, alts: []string{prior}}, false)
		require.NoError(t, err)
		assert.Equal(t, []string{prior}, f.puts)
	})
	// A sync before #1012 stored the chunks at their twin, in their own
	// upload's root, so that root's manifest says nothing against tagging.
	t.Run("at its pre-#1012 twin", func(t *testing.T) {
		const key, twin = "uploads/uploads/u/shard-0/chunk-0.tar.zst", "uploads//uploads/u/shard-0/chunk-0.tar.zst"
		f := &fakeTagging{tags: map[string]map[string]string{twin: {}, "uploads//uploads/u/" + manifest.ManifestFileNameGZ: {}}}
		_, err := tagDataObject(context.Background(), f, manifest.NewStoredUploads(f, "b"), "b", dataObject{key: key, alts: []string{twin}, twin: twin}, false)
		require.NoError(t, err)
		assert.Equal(t, []string{twin}, f.puts)
	})
}

func TestIsManifestObjectKey(t *testing.T) {
	for key, want := range map[string]bool{
		"p/uploads/u/manifest.json.gz":                     true,
		"p/uploads/u/manifest.json":                        true,
		"p/uploads/u/manifest.partial.json.gz":             true,
		"p/uploads/u/manifest.encrypted.json.gz":           true,
		"p/uploads/u/manifest.json.gz.pre-compact.bak":     true,
		"uploads/u/manifest.json.gz":                       true,
		"p/uploads/u/shard-0/chunk-0.tar.zst":              false,
		"p/uploads/u/files/manifest.json.gz":               false,
		"p/uploads/u/files/sub/manifest.encrypted.json":    false,
		"manifest.json.gz":                                 false,
		"p/other/u/manifest.json.gz":                       false,
		"p/uploads/u/shard-0/manifest-but-a-chunk.tar.zst": false,
	} {
		assert.Equal(t, want, isManifestObjectKey(key), key)
	}
}

func TestTagExistingObjects(t *testing.T) {
	f := &fakeTagging{
		tags: map[string]map[string]string{
			"a": {},
			"b": {lifecycle.ChunkTagKey: lifecycle.ChunkTagValue},
			"c": {"team": "x"},
			"d": {},
		},
		putErrs: map[string]error{"d": errors.New("AccessDenied")},
	}
	keys := []string{"a", "b", "c", "d", "missing"}
	for i := 0; i < 40; i++ { // more keys than workers
		k := fmt.Sprintf("n%02d", i)
		f.tags[k] = map[string]string{}
		keys = append(keys, k)
	}
	r := &tagExistingReport{}
	tagExistingObjects(context.Background(), f, "b", objectsAt(keys...), false, r)
	assert.Equal(t, len(keys), r.Objects)
	assert.Equal(t, 42, r.Tagged)
	assert.Equal(t, 1, r.AlreadyTagged)
	assert.Equal(t, 2, r.Failed)
	assert.Len(t, r.Failures, 2)
	assert.Equal(t, "x", f.tags["c"]["team"])

	err := tagExistingError(r, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("2 of %d", len(keys)))

	dry := &tagExistingReport{DryRun: true}
	g := &fakeTagging{tags: map[string]map[string]string{"a": {}, "b": {lifecycle.ChunkTagKey: lifecycle.ChunkTagValue}}}
	tagExistingObjects(context.Background(), g, "b", objectsAt("a", "b"), true, dry)
	assert.Empty(t, g.puts, "a dry run must not write tags")
	assert.Equal(t, 1, dry.Tagged)
	assert.Equal(t, 1, dry.AlreadyTagged)
	assert.NoError(t, tagExistingError(dry, nil))

	tagExistingObjects(context.Background(), g, "b", nil, false, &tagExistingReport{})
}

// TestTagExistingObjects_ListsEachPriorRootOnce pins #1691 item 5: every
// object found at its prior key asks whether an upload is stored in that
// key's root, and a new StoredUploads per object meant its cache never
// helped: 100 chunks in one root cost 200 identical LISTs (the root and its
// pre-#1012 twin, for each chunk). The workers share one now, so each root is
// listed once.
func TestTagExistingObjects_ListsEachPriorRootOnce(t *testing.T) {
	f := &fakeTagging{tags: map[string]map[string]string{}}
	var objects []dataObject
	for i := 0; i < 100; i++ {
		prior := fmt.Sprintf("uploads/u/shard-0/chunk-rebalance-%d.tar.zst", i)
		f.tags[prior] = map[string]string{}
		objects = append(objects, dataObject{key: "uploads/" + prior, alts: []string{prior}})
	}
	r := &tagExistingReport{}
	tagExistingObjects(context.Background(), f, "b", objects, false, r)
	require.Equal(t, 100, r.Tagged, "every chunk is at a prior key no upload is stored at: %v", r.Failures)
	assert.Equal(t, 2, f.lists, "uploads/u/ and /uploads/u/, each listed once")
}

func TestTagExistingError_Unreadable(t *testing.T) {
	err := tagExistingError(&tagExistingReport{}, []unreadableManifest{{UploadID: "u-9", Err: errors.New("kms denied")}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "u-9")
	assert.Contains(t, err.Error(), "could not be read")
}

func TestPrintTagExistingReport(t *testing.T) {
	r := &tagExistingReport{Bucket: "b", Prefix: "p", DryRun: true, Uploads: 2, Objects: 3, Tagged: 1, AlreadyTagged: 1, Failed: 1,
		Failures: []string{"p/x: read tags: NoSuchKey"}, UnreadableUploads: []string{"u-9: kms denied"}}
	var text bytes.Buffer
	require.NoError(t, printTagExistingReport(&text, r, false))
	for _, want := range []string{"s3://b/p: 2 upload(s), 3 data object(s)", "would tag:", "already tagged:", "p/x: read tags", "u-9: kms denied", "Dry run"} {
		assert.Contains(t, text.String(), want)
	}

	var js bytes.Buffer
	require.NoError(t, printTagExistingReport(&js, r, true))
	var back tagExistingReport
	require.NoError(t, json.Unmarshal(js.Bytes(), &back))
	assert.Equal(t, *r, back)
}

func TestLifecycleTagExistingCmd(t *testing.T) {
	c := NewLifecycleCmd()
	sub, _, err := c.Find([]string{"tag-existing"})
	require.NoError(t, err)
	require.Equal(t, "tag-existing", sub.Name())
	for _, name := range []string{"dry-run", "region", "json"} {
		assert.NotNil(t, sub.Flags().Lookup(name), name)
	}

	for _, args := range [][]string{{"tag-existing", "not-an-s3-url"}, {"tag-existing", "s3://"}} {
		c := NewLifecycleCmd()
		c.SetArgs(args)
		c.SetOut(&bytes.Buffer{})
		c.SetErr(&bytes.Buffer{})
		err := c.Execute()
		require.Error(t, err, args)
		assert.ErrorIs(t, err, ErrUsage, args)
	}
}

// fakeBucketLifecycle is a bucket with no lifecycle configuration that records
// the rules applied to it.
type fakeBucketLifecycle struct{ applied int }

func (f *fakeBucketLifecycle) PutBucketLifecycleConfiguration(_ context.Context, _ *s3.PutBucketLifecycleConfigurationInput, _ ...func(*s3.Options)) (*s3.PutBucketLifecycleConfigurationOutput, error) {
	f.applied++
	return &s3.PutBucketLifecycleConfigurationOutput{}, nil
}

func (f *fakeBucketLifecycle) GetBucketLifecycleConfiguration(context.Context, *s3.GetBucketLifecycleConfigurationInput, ...func(*s3.Options)) (*s3.GetBucketLifecycleConfigurationOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "NoSuchLifecycleConfiguration"}
}

func (f *fakeBucketLifecycle) DeleteBucketLifecycle(context.Context, *s3.DeleteBucketLifecycleInput, ...func(*s3.Options)) (*s3.DeleteBucketLifecycleOutput, error) {
	return &s3.DeleteBucketLifecycleOutput{}, nil
}

// TestApplyLifecycleTemplate_SaysOnlyTaggedDataTiers (#1077): chunk tagging is
// opt-in, so a template tiers nothing an upload didn't tag. Applying one must
// say so, and say how to tag new uploads and existing data.
func TestApplyLifecycleTemplate_SaysOnlyTaggedDataTiers(t *testing.T) {
	f := &fakeBucketLifecycle{}
	tmpl, err := lifecycle.TemplateFor("archive-optimization", "backup")
	require.NoError(t, err)
	out := captureStdout(t, func() { err = applyLifecycleTemplate(context.Background(), lifecycle.NewManager(f, "b"), tmpl) })
	require.NoError(t, err)
	require.Equal(t, 1, f.applied)
	for _, want := range []string{lifecycle.ChunkTagging, "--tag-chunks", "tag_chunks", "cargoship lifecycle tag-existing"} {
		assert.Contains(t, out, want)
	}
}
