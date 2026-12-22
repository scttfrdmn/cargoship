package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// unlistedTagging is a fakeTagging whose every LIST fails.
type unlistedTagging struct{ *fakeTagging }

func (unlistedTagging) ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	return nil, errors.New("SlowDown")
}

// TestJudgeTaggedOutside pins #2770: tag-existing judges, before it tags
// anything, each object the manifests name that it would tag outside the
// roots of the uploads whose manifests it read, where S3 stores it. One in
// no upload's root, or another upload's, refuses the run; with
// --allow-outside-objects the first is tagged and named, and the other
// kept. One in the root of an upload of the prefix that holds no manifest, a
// pruned version's, one that already carries the tag, and one S3 doesn't
// store refuse nothing.
func TestJudgeTaggedOutside(t *testing.T) {
	const prefix = "p"
	chunk := map[string]string{lifecycle.ChunkTagKey: lifecycle.ChunkTagValue}
	m := func(id string, keys ...string) *manifest.Manifest {
		mf := &manifest.Manifest{UploadID: id, Bucket: "b", Prefix: prefix}
		for _, k := range keys {
			mf.Chunks = append(mf.Chunks, manifest.ChunkEntry{S3Key: k})
		}
		return mf
	}
	for _, tc := range []struct {
		name     string
		ms       []*manifest.Manifest
		stored   map[string]map[string]string
		unlisted bool
		allow    bool
		// refused is the start of the refusal, "" for none; outside the
		// keys tagged outside the roots, and kept the key whose object is
		// kept with why.
		refused, keptKey, kept string
		outside                []string
	}{
		{name: "inside the roots", ms: []*manifest.Manifest{m("u1", "uploads/u1/shard-0/chunk-0.tar.zst")},
			stored: map[string]map[string]string{"p/uploads/u1/shard-0/chunk-0.tar.zst": {}}},
		{name: "a pruned version's root, which holds no manifest",
			ms:     []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")},
			stored: map[string]map[string]string{"p/uploads/u1/shard-0/chunk-0.tar.zst": {}}},
		{name: "another upload's root, which holds its manifest",
			ms: []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")},
			stored: map[string]map[string]string{"p/uploads/u1/shard-0/chunk-0.tar.zst": {},
				"p/uploads/u1/manifest.json.gz": {}},
			refused: `the first "s3://b/p/uploads/u1/shard-0/chunk-0.tar.zst"`},
		{name: "another upload's root, with the flag",
			ms: []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")},
			stored: map[string]map[string]string{"p/uploads/u1/shard-0/chunk-0.tar.zst": {},
				"p/uploads/u1/manifest.json.gz": {}},
			allow: true, keptKey: "p/uploads/u1/shard-0/chunk-0.tar.zst", kept: "may be another upload's (one is stored at p/uploads/u1/)"},
		{name: "in no upload's root", ms: []*manifest.Manifest{m("u1", "notes/x")},
			stored:  map[string]map[string]string{"p/notes/x": {}},
			refused: `the first "s3://b/p/notes/x"`},
		{name: "in no upload's root, with the flag", ms: []*manifest.Manifest{m("u1", "notes/x")},
			stored: map[string]map[string]string{"p/notes/x": {}}, allow: true, outside: []string{"p/notes/x"}},
		{name: "already tagged", ms: []*manifest.Manifest{m("u1", "notes/x")},
			stored: map[string]map[string]string{"p/notes/x": chunk}},
		{name: "not stored", ms: []*manifest.Manifest{m("u1", "notes/x")}, stored: map[string]map[string]string{}},
		{name: "a root that can't be listed", ms: []*manifest.Manifest{m("u1", "sub/uploads/u9/x")},
			stored: map[string]map[string]string{"p/sub/uploads/u9/x": {}}, unlisted: true,
			keptKey: "p/sub/uploads/u9/x", kept: "can't check whether another upload stores it: list s3://b/p/sub/uploads/u9/manifest.: SlowDown"},
		{name: "a rooted upload's own rooted root",
			ms:     []*manifest.Manifest{{UploadID: "u1", Bucket: "b", Prefix: "/p", Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}}}},
			stored: map[string]map[string]string{"/p/uploads/u1/shard-0/chunk-0.tar.zst": {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeTagging{tags: tc.stored}
			var api objectTaggingAPI = f
			if tc.unlisted {
				api = unlistedTagging{f}
			}
			objects := dataObjectKeys(tc.ms, prefix)
			judged, outside, err := judgeTaggedOutside(context.Background(), api, "b", prefix, tc.ms, objects, tc.allow)
			assert.Empty(t, f.puts, "nothing is tagged")
			if tc.refused != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, "refusing to tag the data objects under s3://b/p, so nothing was tagged")
				assert.ErrorContains(t, err, tc.refused)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.outside, outside)
			require.Len(t, judged, len(objects))
			for _, o := range judged {
				if o.key == tc.keptKey {
					assert.Contains(t, o.kept, tc.kept)
					continue
				}
				assert.Empty(t, o.kept, "%s", o.key)
			}
		})
	}
}

// TestTagDataObject_TagsWhereItWasJudged: an object judgeTaggedOutside
// located is tagged at the key it found it at, without reading again, and
// one it kept isn't tagged (#2770).
func TestTagDataObject_TagsWhereItWasJudged(t *testing.T) {
	f := &fakeTagging{tags: map[string]map[string]string{"p/uploads/u1/a": {}, "p/notes/x": {}}}
	stored := manifest.NewStoredUploads(f, "b")
	l := locateDataObject(context.Background(), f, "b", dataObject{key: "p/uploads/u1/a"})
	require.NoError(t, l.err)
	_, err := tagDataObject(context.Background(), f, stored, "b", dataObject{key: "p/uploads/u1/a", alts: []string{"p/notes/x"},
		located: &l}, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"p/uploads/u1/a"}, f.puts, "tagged where it was judged")

	// Gone from where it was judged: not looked for at another key.
	f.puts = nil
	delete(f.tags, "p/uploads/u1/a")
	_, err = tagDataObject(context.Background(), f, stored, "b", dataObject{key: "p/uploads/u1/a", alts: []string{"p/notes/x"},
		located: &l}, false)
	require.ErrorContains(t, err, "where it was judged")
	assert.Empty(t, f.puts, "not tagged at another key")

	f.puts = nil
	_, err = tagDataObject(context.Background(), f, stored, "b", dataObject{key: "p/notes/x", kept: "kept"}, false)
	require.EqualError(t, err, "kept")
	assert.Empty(t, f.puts)
	assert.Empty(t, f.tags["p/notes/x"][lifecycle.ChunkTagKey], fmt.Sprint(f.tags))
}

// TestTagDataObject_ReadsTheTagsAgainBeforeItWrites pins #2777 review, 3: an
// object judgeTaggedOutside located was tagged from the tags it read then,
// and PutObjectTagging replaces the whole set, so a tag added since, such as
// a legal hold's, was dropped. Every object is judged before any is tagged,
// so the window was the whole run's. Its tags are read again, where it was
// found, just before they are written, as v0.54.0 read them.
func TestTagDataObject_ReadsTheTagsAgainBeforeItWrites(t *testing.T) {
	f := &fakeTagging{tags: map[string]map[string]string{"p/notes/x": {"team": "genomics"}}}
	o := dataObject{key: "p/notes/x"}
	l := locateDataObject(context.Background(), f, "b", o)
	require.NoError(t, l.err)
	o.located = &l
	f.tags["p/notes/x"]["retain"] = "legal" // added between the passes

	_, err := tagDataObject(context.Background(), f, manifest.NewStoredUploads(f, "b"), "b", o, false)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"team": "genomics", "retain": "legal", lifecycle.ChunkTagKey: lifecycle.ChunkTagValue},
		f.tags["p/notes/x"], "the tag added between the passes is kept")
}

// TestJudgeTaggedOutside_JudgesCleanedObjectsAndCopies pins #2777 review, 1:
// a direct file a release before #2052 stored under the prefix as path.Join
// cleaned it, and the copy of one a resume kept there, weren't judged, so
// only Holding guarded them. A version planted under a//b naming another
// upload's file had its copy, a/b/uploads/<that id>/files/…, which is in no
// root of the uploads here, tagged with no flag. They are judged as every
// other object now; an upload's own, in its root under the prefix cleaned,
// is tagged as before.
func TestJudgeTaggedOutside_JudgesCleanedObjectsAndCopies(t *testing.T) {
	direct := func(prefix, id string, files ...string) *manifest.Manifest {
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: prefix, SourcePath: "/src"}
		for _, k := range files {
			m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + k[strings.LastIndex(k, "/files/")+len("/files/"):],
				S3Key: k, Size: 1})
		}
		return m
	}
	for _, tc := range []struct {
		name, prefix string
		m            *manifest.Manifest
		stored       []string
		refused      string
	}{
		{name: "another upload's copy", prefix: "a//b", m: direct("a//b", "u2", "uploads/u1/files/notes/x"),
			stored: []string{"a/b/uploads/u1/files/notes/x"}, refused: `the first "s3://b/a/b/uploads/u1/files/notes/x"`},
		{name: "the upload's own copy", prefix: "a//b", m: direct("a//b", "u1", "uploads/u1/files/notes/x"),
			stored: []string{"a/b/uploads/u1/files/notes/x"}},
		{name: "the upload's own file under the prefix cleaned", prefix: "x//y",
			m: direct("x//y", "V", "x/y/uploads/V/files/a.txt"), stored: []string{"x/y/uploads/V/files/a.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tags := map[string]map[string]string{}
			for _, k := range tc.stored {
				tags[k] = map[string]string{}
			}
			f := &fakeTagging{tags: tags}
			ms := []*manifest.Manifest{tc.m}
			objects := dataObjectKeys(ms, tc.prefix)
			var keys []string
			for _, o := range objects {
				keys = append(keys, o.key)
			}
			require.Subset(t, keys, tc.stored, "the manifest names, or copies, %v", tc.stored)
			_, _, err := judgeTaggedOutside(context.Background(), f, "b", tc.prefix, ms, objects, false)
			if tc.refused == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.refused)
			assert.Empty(t, f.puts)
		})
	}
}

// TestJudgeTaggedOutside_JudgesByTheNamingUploadsRoots pins #2777 review, 2:
// an object in the root of any upload here counted as inside, so a version
// planted as u2 had the operator tag an object in u1's root that u1's
// manifest doesn't name, as one a planter stored there. A key is inside now
// only in the root of an upload whose manifest names it. An incremental
// chain's chunk in an earlier version's root, which that version names, and
// a pruned version's chunk in its root, which holds no manifest, are tagged
// as before.
func TestJudgeTaggedOutside_JudgesByTheNamingUploadsRoots(t *testing.T) {
	const prefix = "p"
	m := func(id string, keys ...string) *manifest.Manifest {
		mf := &manifest.Manifest{UploadID: id, Bucket: "b", Prefix: prefix}
		for _, k := range keys {
			mf.Chunks = append(mf.Chunks, manifest.ChunkEntry{S3Key: k})
		}
		return mf
	}
	stored := func(keys ...string) map[string]map[string]string {
		tags := map[string]map[string]string{}
		for _, k := range keys {
			tags[k] = map[string]string{}
		}
		return tags
	}
	for _, tc := range []struct {
		name    string
		ms      []*manifest.Manifest
		stored  map[string]map[string]string
		refused string
	}{
		{name: "an orphan in another upload's root",
			ms: []*manifest.Manifest{m("u1", "uploads/u1/shard-0/chunk-0.tar.zst"),
				m("u2", "uploads/u2/shard-0/chunk-0.tar.zst", "uploads/u1/shard-0/chunk-orphan.tar.zst")},
			stored: stored("p/uploads/u1/manifest.json.gz", "p/uploads/u1/shard-0/chunk-0.tar.zst",
				"p/uploads/u1/shard-0/chunk-orphan.tar.zst", "p/uploads/u2/manifest.json.gz", "p/uploads/u2/shard-0/chunk-0.tar.zst"),
			refused: `the first "s3://b/p/uploads/u1/shard-0/chunk-orphan.tar.zst"`},
		{name: "an incremental chain's chunk in an earlier version's root",
			ms: []*manifest.Manifest{m("v1", "uploads/v1/shard-0/chunk-0.tar.zst"),
				m("v2", "uploads/v1/shard-0/chunk-0.tar.zst", "uploads/v2/shard-0/chunk-0.tar.zst")},
			stored: stored("p/uploads/v1/manifest.json.gz", "p/uploads/v1/shard-0/chunk-0.tar.zst",
				"p/uploads/v2/manifest.json.gz", "p/uploads/v2/shard-0/chunk-0.tar.zst")},
		{name: "a pruned version's chunk",
			ms:     []*manifest.Manifest{m("v3", "uploads/v0/shard-0/chunk-0.tar.zst", "uploads/v3/shard-0/chunk-0.tar.zst")},
			stored: stored("p/uploads/v0/shard-0/chunk-0.tar.zst", "p/uploads/v3/manifest.json.gz", "p/uploads/v3/shard-0/chunk-0.tar.zst")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeTagging{tags: tc.stored}
			_, _, err := judgeTaggedOutside(context.Background(), f, "b", prefix, tc.ms, dataObjectKeys(tc.ms, prefix), false)
			if tc.refused == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.refused)
			assert.ErrorContains(t, err, "named by upload u2: in s3://b/p/uploads/u1/, the root of an upload whose manifest is stored there")
		})
	}
}

// TestJudgeTaggedOutside_KeepsANestedDatasetsUploadWithNoManifest pins #2777
// review, 4: with --allow-outside-objects, an object in the uploads/<id>/ of
// a dataset inside the prefix whose root holds no manifest, as a run still
// storing it has none yet (#1691), was taken for one in no upload's root and
// tagged, though the flag promises never to tag another upload's. It is
// kept now, and refuses the run without the flag. One in an upload-shaped
// root of the prefix's own parent, as a balance before #1637 stored a chunk
// under the prefix "uploads" at uploads/<id>/… (#2769), is tagged with the
// flag as before.
func TestJudgeTaggedOutside_KeepsANestedDatasetsUploadWithNoManifest(t *testing.T) {
	m := func(prefix, id string, keys ...string) *manifest.Manifest {
		mf := &manifest.Manifest{UploadID: id, Bucket: "b", Prefix: prefix}
		for _, k := range keys {
			mf.Chunks = append(mf.Chunks, manifest.ChunkEntry{S3Key: k})
		}
		return mf
	}
	const nested = "p/sub/uploads/n1/shard-0/chunk-0.tar.zst"
	t.Run("a nested dataset's upload", func(t *testing.T) {
		ms := []*manifest.Manifest{m("p", "u1", "sub/uploads/n1/shard-0/chunk-0.tar.zst")}
		for _, allow := range []bool{false, true} {
			f := &fakeTagging{tags: map[string]map[string]string{nested: {}}}
			judged, outside, err := judgeTaggedOutside(context.Background(), f, "b", "p", ms, dataObjectKeys(ms, "p"), allow)
			if !allow {
				require.Error(t, err)
				assert.ErrorContains(t, err, "in s3://b/p/sub/uploads/n1/, the root of an upload of a dataset inside the "+
					"prefix, which holds no manifest")
				continue
			}
			require.NoError(t, err)
			assert.Empty(t, outside, "never tagged as in no upload's root")
			require.Len(t, judged, 1)
			assert.Contains(t, judged[0].kept, "may be another upload's")
		}
	})
	t.Run("a balance's chunk before #1637 under the prefix uploads", func(t *testing.T) {
		// At its prior key, in the upload-shaped uploads/u3/ of the bucket
		// root, the prefix's parent (#2769).
		const key = "uploads/u3/shard-0/chunk-rebalance-0.tar.zst"
		ms := []*manifest.Manifest{m("uploads", "u3", "uploads/u3/shard-0/chunk-rebalance-0.tar.zst")}
		f := &fakeTagging{tags: map[string]map[string]string{key: {}}}
		judged, outside, err := judgeTaggedOutside(context.Background(), f, "b", "uploads", ms, dataObjectKeys(ms, "uploads"), true)
		require.NoError(t, err)
		assert.Equal(t, []string{key}, outside)
		require.Len(t, judged, 1)
		assert.Empty(t, judged[0].kept)
	})
}
