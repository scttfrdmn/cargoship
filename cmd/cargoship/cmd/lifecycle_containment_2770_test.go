package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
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

// taggingKept returns the objects of judged that judgeTaggedOutside kept, by key.
func taggingKept(judged []dataObject) map[string]*keptObject {
	kept := map[string]*keptObject{}
	for _, o := range judged {
		if o.kept != nil {
			kept[o.key] = o.kept
		}
	}
	return kept
}

// storedTags2770 is the tags of keys stored with none.
func storedTags2770(keys ...string) map[string]map[string]string {
	tags := map[string]map[string]string{}
	for _, k := range keys {
		tags[k] = map[string]string{}
	}
	return tags
}

// chunkedManifest2770 is a manifest of upload id under prefix naming keys
// as its chunks.
func chunkedManifest2770(prefix, id string, keys ...string) *manifest.Manifest {
	m := &manifest.Manifest{UploadID: id, Bucket: "b", Prefix: prefix}
	for _, k := range keys {
		m.Chunks = append(m.Chunks, manifest.ChunkEntry{S3Key: k})
	}
	return m
}

// TestJudgeTaggedOutside pins #2770: tag-existing judges, before it tags
// anything, each object the manifests name that it would tag outside the
// roots of the uploads whose manifests it read, where S3 stores it. The
// #2777 review, round 2: each on its own. One in no upload's root, or
// another upload's, is kept, and the rest are tagged; with
// --allow-outside-objects the first is tagged and named, and the other kept.
// One in the root of an upload of the prefix that holds no manifest is a
// pruned version's, and tagged, only when a manifest that names it records
// a compaction (finding 2), and one in the root of an upload whose manifest
// can't be read is kept (finding 1). One that already carries the tag is
// judged as any other (finding 4), and one S3 doesn't store is left to the
// tagging pass.
func TestJudgeTaggedOutside(t *testing.T) {
	const prefix = "p"
	chunk := map[string]string{lifecycle.ChunkTagKey: lifecycle.ChunkTagValue}
	m := func(id string, keys ...string) *manifest.Manifest { return chunkedManifest2770(prefix, id, keys...) }
	compaction := func(m *manifest.Manifest) *manifest.Manifest {
		m.Compaction = &manifest.CompactionRecord{CargoshipVersion: "0.55.0"}
		return m
	}
	const pruned = "p/uploads/u1/shard-0/chunk-0.tar.zst"
	for _, tc := range []struct {
		name       string
		ms         []*manifest.Manifest
		unreadable []string
		stored     map[string]map[string]string
		unlisted   bool
		allow      bool
		// kept is, by key, the start of why its object is kept; outsideKept
		// those of them in no upload's root; outside the keys tagged in no
		// upload's root.
		kept        map[string]string
		outsideKept []string
		outside     []string
	}{
		{name: "inside the roots", ms: []*manifest.Manifest{m("u1", "uploads/u1/shard-0/chunk-0.tar.zst")},
			stored: storedTags2770(pruned)},
		{name: "a root that holds no manifest, named by a version that records no compaction",
			ms: []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")}, stored: storedTags2770(pruned),
			kept: map[string]string{pruned: "its root, s3://b/p/uploads/u1/, holds no manifest yet: an upload still storing"}},
		{name: "a pruned version's root, named by a compaction",
			ms: []*manifest.Manifest{compaction(m("u2", "uploads/u1/shard-0/chunk-0.tar.zst"))}, stored: storedTags2770(pruned)},
		{name: "a pruned version's root, named by a compaction a prune before v0.55.0 stored",
			ms:     []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")},
			stored: storedTags2770(pruned, "p/uploads/u2/manifest.json.gz"+manifest.CompactionBackupSuffix)},
		{name: "a root that holds no manifest, with the flag", allow: true,
			ms: []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")}, stored: storedTags2770(pruned),
			kept: map[string]string{pruned: "its root, s3://b/p/uploads/u1/, holds no manifest yet"}},
		{name: "the root of an upload whose manifest can't be read",
			ms: []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")}, unreadable: []string{"u1"},
			stored: storedTags2770(pruned, "p/uploads/u1/manifest.json.gz"),
			kept: map[string]string{pruned: "it is in s3://b/p/uploads/u1/, the root of upload u1 here, whose manifest " +
				"can't be read"}},
		{name: "another upload's root, which holds its manifest",
			ms: []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")}, stored: storedTags2770(pruned, "p/uploads/u1/manifest.json.gz"),
			kept: map[string]string{pruned: "the object there may be another upload's (one is stored at p/uploads/u1/)"}},
		{name: "another upload's root, with the flag", allow: true,
			ms: []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")}, stored: storedTags2770(pruned, "p/uploads/u1/manifest.json.gz"),
			kept: map[string]string{pruned: "the object there may be another upload's (one is stored at p/uploads/u1/)"}},
		{name: "in no upload's root", ms: []*manifest.Manifest{m("u1", "notes/x")}, stored: storedTags2770("p/notes/x"),
			kept: map[string]string{"p/notes/x": "it is in no upload's root"}, outsideKept: []string{"p/notes/x"}},
		{name: "in no upload's root, with the flag", ms: []*manifest.Manifest{m("u1", "notes/x")},
			stored: storedTags2770("p/notes/x"), allow: true, outside: []string{"p/notes/x"}},
		{name: "already tagged", ms: []*manifest.Manifest{m("u1", "notes/x")},
			stored: map[string]map[string]string{"p/notes/x": chunk},
			kept:   map[string]string{"p/notes/x": "it is in no upload's root"}, outsideKept: []string{"p/notes/x"}},
		{name: "not stored", ms: []*manifest.Manifest{m("u1", "notes/x")}, stored: storedTags2770()},
		{name: "a root that can't be listed", ms: []*manifest.Manifest{m("u1", "sub/uploads/u9/x")},
			stored: storedTags2770("p/sub/uploads/u9/x"), unlisted: true,
			kept: map[string]string{"p/sub/uploads/u9/x": "can't check whether another upload stores it: list " +
				"s3://b/p/sub/uploads/u9/manifest.: SlowDown"}},
		{name: "a rooted upload's own rooted root",
			ms:     []*manifest.Manifest{{UploadID: "u1", Bucket: "b", Prefix: "/p", Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}}}},
			stored: storedTags2770("/p/uploads/u1/shard-0/chunk-0.tar.zst")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeTagging{tags: tc.stored}
			var api objectTaggingAPI = f
			if tc.unlisted {
				api = unlistedTagging{f}
			}
			var unreadable []unreadableManifest
			for _, id := range tc.unreadable {
				unreadable = append(unreadable, unreadableManifest{UploadID: id, Err: errors.New("corrupt")})
			}
			objects := dataObjectKeys(tc.ms, prefix)
			judged, outside := judgeTaggedOutside(context.Background(), api, "b", prefix, tc.ms, unreadable, objects, tc.allow)
			assert.Empty(t, f.puts, "nothing is tagged")
			assert.Equal(t, tc.outside, outside)
			require.Len(t, judged, len(objects))
			kept := taggingKept(judged)
			assert.Len(t, kept, len(tc.kept), "%v", kept)
			for key, why := range tc.kept {
				require.Contains(t, kept, key)
				assert.True(t, strings.HasPrefix(kept[key].Reason, why), "%s: %s", key, kept[key].Reason)
				assert.Equal(t, slices.Contains(tc.outsideKept, key), kept[key].Outside, "%s", key)
				assert.Equal(t, tc.ms[0].UploadID, kept[key].NamedBy[0])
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
	_, err = tagDataObject(context.Background(), f, stored, "b", dataObject{key: "p/notes/x", kept: &keptObject{Reason: "kept"}}, false)
	require.EqualError(t, err, "kept")
	assert.Empty(t, f.puts)
	assert.Empty(t, f.tags["p/notes/x"][lifecycle.ChunkTagKey], fmt.Sprint(f.tags))
}

// TestTagExistingObjects_NamesTheKeptAndTagsTheRest pins the #2777 review,
// round 2: an object judgeTaggedOutside kept is named in the report, with
// why, counted among the objects and not among the failures, and every
// other is tagged; the run's error names the first kept, quoted, and how
// many.
func TestTagExistingObjects_NamesTheKeptAndTagsTheRest(t *testing.T) {
	f := &fakeTagging{tags: storedTags2770("p/uploads/u1/a", "p/notes/x")}
	objects := []dataObject{{key: "p/notes/x", by: []string{"u1"},
		kept: &keptObject{Key: "p/notes/x", NamedBy: []string{"u1"}, Reason: "it is in no upload's root", Outside: true}},
		{key: "p/uploads/u1/a", by: []string{"u1"}}}
	report := &tagExistingReport{Bucket: "b", Prefix: "p"}
	tagExistingObjects(context.Background(), f, "b", objects, false, report)
	assert.Equal(t, []string{"p/uploads/u1/a"}, f.puts, "the rest are tagged")
	assert.Equal(t, 2, report.Objects)
	assert.Equal(t, 1, report.Tagged)
	assert.Zero(t, report.Failed)
	require.Len(t, report.KeptObjects, 1)
	assert.Equal(t, "p/notes/x", report.KeptObjects[0].Key)

	var out strings.Builder
	require.NoError(t, printTagExistingReport(&out, report, false))
	assert.Contains(t, out.String(), "kept:            1")
	assert.Contains(t, out.String(), "s3://b/p/notes/x, named by upload u1: it is in no upload's root")
	out.Reset()
	require.NoError(t, printTagExistingReport(&out, report, true))
	assert.Contains(t, out.String(), `"kept_objects"`)
	assert.Contains(t, out.String(), `"reason": "it is in no upload's root"`)

	err := tagExistingError(report, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, `1 data object(s) the manifests under s3://b/p name were kept untagged`)
	assert.ErrorContains(t, err, `the first "s3://b/p/notes/x"`)
	assert.ErrorContains(t, err, "--allow-outside-objects tags those")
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
		kept         string
	}{
		{name: "another upload's copy", prefix: "a//b", m: direct("a//b", "u2", "uploads/u1/files/notes/x"),
			stored: []string{"a/b/uploads/u1/files/notes/x"}, kept: "a/b/uploads/u1/files/notes/x"},
		{name: "the upload's own copy", prefix: "a//b", m: direct("a//b", "u1", "uploads/u1/files/notes/x"),
			stored: []string{"a/b/uploads/u1/files/notes/x"}},
		{name: "the upload's own file under the prefix cleaned", prefix: "x//y",
			m: direct("x//y", "V", "x/y/uploads/V/files/a.txt"), stored: []string{"x/y/uploads/V/files/a.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeTagging{tags: storedTags2770(tc.stored...)}
			ms := []*manifest.Manifest{tc.m}
			objects := dataObjectKeys(ms, tc.prefix)
			var keys []string
			for _, o := range objects {
				keys = append(keys, o.key)
			}
			require.Subset(t, keys, tc.stored, "the manifest names, or copies, %v", tc.stored)
			judged, _ := judgeTaggedOutside(context.Background(), f, "b", tc.prefix, ms, nil, objects, false)
			kept := taggingKept(judged)
			assert.Empty(t, f.puts)
			if tc.kept == "" {
				assert.Empty(t, kept)
				return
			}
			require.Contains(t, kept, tc.kept)
			assert.True(t, kept[tc.kept].copied, "it is a copy")
		})
	}
}

// TestJudgeTaggedOutside_JudgesByTheNamingUploadsRoots pins #2777 review, 2:
// an object in the root of any upload here counted as inside, so a version
// planted as u2 had the operator tag an object in u1's root that u1's
// manifest doesn't name, as one a planter stored there. A key is inside now
// only in the root of an upload whose manifest names it. An incremental
// chain's chunk in an earlier version's root, which that version names, and
// a pruned version's chunk in its root, which holds no manifest, named by a
// compaction, are tagged as before.
func TestJudgeTaggedOutside_JudgesByTheNamingUploadsRoots(t *testing.T) {
	m := func(id string, keys ...string) *manifest.Manifest { return chunkedManifest2770("p", id, keys...) }
	compacted := m("v3", "uploads/v0/shard-0/chunk-0.tar.zst", "uploads/v3/shard-0/chunk-0.tar.zst")
	compacted.Compaction = &manifest.CompactionRecord{CargoshipVersion: "0.55.0"}
	for _, tc := range []struct {
		name   string
		ms     []*manifest.Manifest
		stored map[string]map[string]string
		kept   string
	}{
		{name: "an orphan in another upload's root",
			ms: []*manifest.Manifest{m("u1", "uploads/u1/shard-0/chunk-0.tar.zst"),
				m("u2", "uploads/u2/shard-0/chunk-0.tar.zst", "uploads/u1/shard-0/chunk-orphan.tar.zst")},
			stored: storedTags2770("p/uploads/u1/manifest.json.gz", "p/uploads/u1/shard-0/chunk-0.tar.zst",
				"p/uploads/u1/shard-0/chunk-orphan.tar.zst", "p/uploads/u2/manifest.json.gz", "p/uploads/u2/shard-0/chunk-0.tar.zst"),
			kept: "p/uploads/u1/shard-0/chunk-orphan.tar.zst"},
		{name: "an incremental chain's chunk in an earlier version's root",
			ms: []*manifest.Manifest{m("v1", "uploads/v1/shard-0/chunk-0.tar.zst"),
				m("v2", "uploads/v1/shard-0/chunk-0.tar.zst", "uploads/v2/shard-0/chunk-0.tar.zst")},
			stored: storedTags2770("p/uploads/v1/manifest.json.gz", "p/uploads/v1/shard-0/chunk-0.tar.zst",
				"p/uploads/v2/manifest.json.gz", "p/uploads/v2/shard-0/chunk-0.tar.zst")},
		{name: "a pruned version's chunk", ms: []*manifest.Manifest{compacted},
			stored: storedTags2770("p/uploads/v0/shard-0/chunk-0.tar.zst", "p/uploads/v3/manifest.json.gz", "p/uploads/v3/shard-0/chunk-0.tar.zst")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeTagging{tags: tc.stored}
			judged, _ := judgeTaggedOutside(context.Background(), f, "b", "p", tc.ms, nil, dataObjectKeys(tc.ms, "p"), false)
			kept := taggingKept(judged)
			if tc.kept == "" {
				assert.Empty(t, kept)
				return
			}
			require.Len(t, kept, 1, "%v", kept)
			require.Contains(t, kept, tc.kept)
			assert.Equal(t, []string{"u2"}, kept[tc.kept].NamedBy)
			assert.Equal(t, "the object there may be another upload's (one is stored at p/uploads/u1/)", kept[tc.kept].Reason)
		})
	}
}

// TestJudgeTaggedOutside_KeepsANestedDatasetsUploadWithNoManifest pins #2777
// review, 4: with --allow-outside-objects, an object in the uploads/<id>/ of
// a dataset inside the prefix whose root holds no manifest, as a run still
// storing it has none yet (#1691), was taken for one in no upload's root and
// tagged, though the flag promises never to tag another upload's. It is
// kept now, with the flag or without, when another root of that dataset's
// tree holds a manifest (round 2, finding 3). One in a tree none of whose
// roots holds one is in no upload's root, as one in an upload-shaped root
// of the prefix's own parent is, where a balance before #1637 stored a
// chunk under the prefix "uploads", at uploads/<id>/… (#2769): the flag
// tags it.
func TestJudgeTaggedOutside_KeepsANestedDatasetsUploadWithNoManifest(t *testing.T) {
	const nested = "p/sub/uploads/n1/shard-0/chunk-0.tar.zst"
	ms := []*manifest.Manifest{chunkedManifest2770("p", "u1", "sub/uploads/n1/shard-0/chunk-0.tar.zst")}
	t.Run("a nested dataset's upload", func(t *testing.T) {
		for _, allow := range []bool{false, true} {
			f := &fakeTagging{tags: storedTags2770(nested, "p/sub/uploads/n0/manifest.json.gz")}
			judged, outside := judgeTaggedOutside(context.Background(), f, "b", "p", ms, nil, dataObjectKeys(ms, "p"), allow)
			assert.Empty(t, outside, "never tagged as in no upload's root")
			require.Len(t, judged, 1)
			require.NotNil(t, judged[0].kept, "allow %v", allow)
			assert.Equal(t, "it is in s3://b/p/sub/uploads/n1/, the root of an upload that holds no manifest yet: an "+
				"upload still storing (#1691), or another's, as another root of its tree, s3://b/p/sub/uploads/n0/, holds "+
				"one", judged[0].kept.Reason)
			assert.False(t, judged[0].kept.Outside)
		}
	})
	t.Run("a nested tree no root of which holds a manifest", func(t *testing.T) {
		f := &fakeTagging{tags: storedTags2770(nested)}
		judged, outside := judgeTaggedOutside(context.Background(), f, "b", "p", ms, nil, dataObjectKeys(ms, "p"), true)
		assert.Equal(t, []string{nested}, outside, "the flag tags it")
		require.Len(t, judged, 1)
		assert.Nil(t, judged[0].kept)
	})
	t.Run("a balance's chunk before #1637 under the prefix uploads", func(t *testing.T) {
		// At its prior key, in the upload-shaped uploads/u3/ of the bucket
		// root, the prefix's parent (#2769).
		const key = "uploads/u3/shard-0/chunk-rebalance-0.tar.zst"
		ms := []*manifest.Manifest{chunkedManifest2770("uploads", "u3", "uploads/u3/shard-0/chunk-rebalance-0.tar.zst")}
		f := &fakeTagging{tags: storedTags2770(key)}
		judged, outside := judgeTaggedOutside(context.Background(), f, "b", "uploads", ms, nil, dataObjectKeys(ms, "uploads"), true)
		assert.Equal(t, []string{key}, outside)
		require.Len(t, judged, 1)
		assert.Nil(t, judged[0].kept)
	})
}

// TestJudgeTaggedOutside_JudgesEverySpellingOfAnUploadsRoot pins the #2777
// review, round 2, finding 3: with --allow-outside-objects, an object in the
// root of an upload that holds no manifest yet, as a run still storing it
// has saved none (#1691), was kept only in a dataset's tree inside the
// prefix as typed. In the root of a nested dataset spelled under the prefix
// with its // or . or .. collapsed, of a sibling dataset another key of it
// is placed in (a prior key the recorded prefix and bucket place, #2769), or
// of either rooted, as a release before v0.44.0 stored s3://b//q, it was
// taken for one in no upload's root and tagged. An object is in an upload's
// root now by every spelling of its key (manifest.UploadRootsOf), and kept
// when another root of that tree, in any spelling, holds a manifest. Only
// in a tree none of whose roots holds one is it in no upload's root, which
// the flag tags.
func TestJudgeTaggedOutside_JudgesEverySpellingOfAnUploadsRoot(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		// o is the object the manifest of u1 names, stored only at at.
		o      dataObject
		at     string
		stored []string
		// kept is the start of why it is kept; "" for one the flag tags.
		kept string
	}{
		{name: "a nested dataset's root, under the prefix with its // collapsed", prefix: "a//b",
			o:      dataObject{key: "a//b/uploads/u1/shard-0/chunk-0.tar.zst", alts: []string{"a/b/sub/uploads/x/shard-0/chunk-0.tar.zst"}},
			at:     "a/b/sub/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"a//b/sub/uploads/u5/manifest.json.gz"},
			kept:   "it is in s3://b/a//b/sub/uploads/x/, the root of an upload that holds no manifest yet"},
		{name: "a nested dataset's root, its manifests stored rooted", prefix: "p",
			o:      dataObject{key: "p/uploads/u1/shard-0/chunk-0.tar.zst", alts: []string{"p/sub/uploads/x/shard-0/chunk-0.tar.zst"}},
			at:     "p/sub/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"/p/sub/uploads/u5/manifest.json.gz"},
			kept:   "it is in s3://b//p/sub/uploads/x/, the root of an upload that holds no manifest yet"},
		{name: "a sibling dataset's root, rooted", prefix: "p",
			o:      dataObject{key: "p/uploads/u1/shard-0/chunk-0.tar.zst", alts: []string{"/q/uploads/x/shard-0/chunk-0.tar.zst"}},
			at:     "/q/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"q/uploads/u5/manifest.json.gz"},
			kept:   "it is in s3://b//q/uploads/x/, the root of an upload that holds no manifest yet"},
		{name: "a sibling dataset's root, at a prior key", prefix: "p",
			o: dataObject{key: "p/uploads/u1/shard-0/chunk-0.tar.zst", alts: []string{"q/uploads/x/shard-0/chunk-0.tar.zst"},
				prior: "q/uploads/x/shard-0/chunk-0.tar.zst"},
			at:     "q/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"q/uploads/u5/manifest.partial.json.gz"},
			kept:   "it is in s3://b/q/uploads/x/, the root of an upload that holds no manifest yet"},
		{name: "a root of a tree that holds no manifest", prefix: "p",
			o: dataObject{key: "p/uploads/u1/shard-0/chunk-0.tar.zst", alts: []string{"q/uploads/x/shard-0/chunk-0.tar.zst"},
				prior: "q/uploads/x/shard-0/chunk-0.tar.zst"},
			at:     "q/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"q/uploads/u5/notes.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeTagging{tags: storedTags2770(append([]string{tc.at}, tc.stored...)...)}
			tc.o.by = []string{"u1"}
			ms := []*manifest.Manifest{chunkedManifest2770(tc.prefix, "u1", "uploads/u1/shard-0/chunk-0.tar.zst")}
			for _, allow := range []bool{true, false} {
				judged, outside := judgeTaggedOutside(context.Background(), f, "b", tc.prefix, ms, nil, []dataObject{tc.o}, allow)
				require.Len(t, judged, 1)
				if tc.kept == "" {
					if allow {
						assert.Equal(t, []string{tc.at}, outside, "the flag tags it")
						assert.Nil(t, judged[0].kept)
						continue
					}
					require.NotNil(t, judged[0].kept)
					assert.True(t, judged[0].kept.Outside, "in no upload's root")
					assert.Contains(t, judged[0].kept.Reason, "it is in no upload's root: s3://b/q/uploads/x/ is shaped like one")
					continue
				}
				assert.Empty(t, outside, "allow %v: the flag never tags it", allow)
				require.NotNil(t, judged[0].kept, "allow %v", allow)
				assert.False(t, judged[0].kept.Outside)
				assert.True(t, strings.HasPrefix(judged[0].kept.Reason, tc.kept), "allow %v: %s", allow, judged[0].kept.Reason)
			}
			assert.Empty(t, f.puts)
		})
	}
}

// untaggedBetweenPasses is a fakeTagging that removes the chunk tag from key
// once its tags are first read, as the judging pass reads them, before the
// tagging pass does.
type untaggedBetweenPasses struct {
	*fakeTagging
	key   string
	mu    sync.Mutex
	reads int
}

func (u *untaggedBetweenPasses) GetObjectTagging(ctx context.Context, in *s3.GetObjectTaggingInput,
	opts ...func(*s3.Options)) (*s3.GetObjectTaggingOutput, error) {
	out, err := u.fakeTagging.GetObjectTagging(ctx, in, opts...)
	if aws.ToString(in.Key) == u.key {
		u.mu.Lock()
		u.reads++
		first := u.reads == 1
		u.mu.Unlock()
		if first {
			u.fakeTagging.mu.Lock()
			delete(u.tags[u.key], lifecycle.ChunkTagKey)
			u.fakeTagging.mu.Unlock()
		}
	}
	return out, err
}

// TestJudgeTaggedOutside_JudgesAnObjectThatAlreadyCarriesTheTag pins the
// #2777 review, round 2, finding 4: an object outside the roots of the
// uploads that name it that already carried the tag was never judged, as
// tag-existing doesn't change its tags. If the tag was removed, or the
// object overwritten, before the tagging pass, which reads its tags again
// (#2777 review, 3), it was tagged unjudged. It is judged as any other now:
// already tagged means only that no PUT is needed. One it keeps is named
// with the tag it carries, which tag-existing never removes.
func TestJudgeTaggedOutside_JudgesAnObjectThatAlreadyCarriesTheTag(t *testing.T) {
	const key = "p/notes/x"
	f := &fakeTagging{tags: map[string]map[string]string{key: {lifecycle.ChunkTagKey: lifecycle.ChunkTagValue}}}
	api := &untaggedBetweenPasses{fakeTagging: f, key: key}
	ms := []*manifest.Manifest{chunkedManifest2770("p", "u1", "notes/x")}
	judged, outside := judgeTaggedOutside(context.Background(), api, "b", "p", ms, nil, dataObjectKeys(ms, "p"), false)
	assert.Empty(t, outside)
	report := &tagExistingReport{Bucket: "b", Prefix: "p"}
	tagExistingObjects(context.Background(), api, "b", judged, false, report)
	assert.Empty(t, f.puts, "the tag removed between the passes, it is not tagged unjudged")
	require.Len(t, report.KeptObjects, 1)
	k := report.KeptObjects[0]
	assert.Equal(t, key, k.Key)
	assert.True(t, k.Outside)
	assert.True(t, k.AlreadyTagged, "it carried the tag when it was judged")
	assert.Contains(t, k.Reason, "it already carries the tag "+lifecycle.ChunkTagging+", which tag-existing never removes")

	// With the flag it is tagged: in no upload's root.
	api = &untaggedBetweenPasses{fakeTagging: f, key: key}
	f.tags[key] = map[string]string{lifecycle.ChunkTagKey: lifecycle.ChunkTagValue}
	judged, outside = judgeTaggedOutside(context.Background(), api, "b", "p", ms, nil, dataObjectKeys(ms, "p"), true)
	assert.Equal(t, []string{key}, outside)
	report = &tagExistingReport{Bucket: "b", Prefix: "p"}
	tagExistingObjects(context.Background(), api, "b", judged, false, report)
	assert.Equal(t, []string{key}, f.puts, "judged, it is tagged where it was judged")
	assert.Equal(t, 1, report.Tagged)
}
