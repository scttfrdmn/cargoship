package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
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

// manifestlessReason2777 is how the reason tag-existing keeps an object in
// a root of the prefix's own that holds no manifest starts (judgeOwnRoot),
// a compaction recorded or not (the #2777 review, round 4, finding 2).
const manifestlessReason2777 = "its root, s3://b/p/uploads/u1/, holds no manifest: it may be the chunk of an upload " +
	"still storing"

// TestJudgeTaggedOutside pins #2770: tag-existing judges, before it tags
// anything, each object the manifests name that it would tag outside the
// roots of the uploads whose manifests it read, where S3 stores it. The
// #2777 review, round 2: each on its own. One in no upload's root, or
// another upload's, is kept, and the rest are tagged; with
// --allow-outside-objects the first is tagged and named, and the other kept.
// One in the root of an upload of the prefix that holds no manifest is
// tagged only with the flag (round 3), a compaction recorded or not (round
// 4, finding 2): a planted manifest can claim one, so it may be the chunk of
// an upload still storing, not a pruned ancestor's. One
// in the root of an upload whose manifest can't be read is kept (finding 1),
// and so is one in an upload's root of another dataset's tree, whatever S3
// lets it list (round 3). One that already carries the tag is judged as any
// other (finding 4), and one S3 doesn't store is left to the tagging pass.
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
		{name: "a root that holds no manifest",
			ms: []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")}, stored: storedTags2770(pruned),
			kept:        map[string]string{pruned: manifestlessReason2777},
			outsideKept: []string{pruned}},
		{name: "a root that holds no manifest, named by a version that records a compaction",
			ms: []*manifest.Manifest{compaction(m("u2", "uploads/u1/shard-0/chunk-0.tar.zst"))}, stored: storedTags2770(pruned),
			kept:        map[string]string{pruned: manifestlessReason2777},
			outsideKept: []string{pruned}},
		{name: "a root that holds no manifest, named by a version with a compaction's backup",
			ms:          []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")},
			stored:      storedTags2770(pruned, "p/uploads/u2/manifest.json.gz"+manifest.CompactionBackupSuffix),
			kept:        map[string]string{pruned: manifestlessReason2777},
			outsideKept: []string{pruned}},
		{name: "a root that holds no manifest, with the flag", allow: true,
			ms: []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")}, stored: storedTags2770(pruned),
			outside: []string{pruned}},
		{name: "a root that holds no manifest, named by a version that records a compaction, with the flag", allow: true,
			ms: []*manifest.Manifest{compaction(m("u2", "uploads/u1/shard-0/chunk-0.tar.zst"))}, stored: storedTags2770(pruned),
			outside: []string{pruned}},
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
		{name: "another dataset's root, which S3 denies listing", ms: []*manifest.Manifest{m("u1", "sub/uploads/u9/x")},
			stored: storedTags2770("p/sub/uploads/u9/x"), unlisted: true, allow: true,
			kept: map[string]string{"p/sub/uploads/u9/x": "it is in s3://b/p/sub/uploads/u9/, the root of an upload in " +
				"another dataset's uploads/ tree"}},
		{name: "a root of the prefix's own that can't be listed", ms: []*manifest.Manifest{m("u2", "uploads/u1/shard-0/chunk-0.tar.zst")},
			stored: storedTags2770(pruned), unlisted: true, allow: true,
			kept: map[string]string{pruned: "can't check whether another upload stores it: list s3://b/p"}},
		// The #2777 review, round 6, finding 3: only with the flag, as in a
		// root of the prefix's own that holds no manifest.
		{name: "a rooted upload's own rooted root, which holds no manifest",
			ms:          []*manifest.Manifest{{UploadID: "u1", Bucket: "b", Prefix: "/p", Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}}}},
			stored:      storedTags2770("/p/uploads/u1/shard-0/chunk-0.tar.zst"),
			kept:        map[string]string{"/p/uploads/u1/shard-0/chunk-0.tar.zst": "its rooted root, s3://b//p/uploads/u1/, holds no manifest"},
			outsideKept: []string{"/p/uploads/u1/shard-0/chunk-0.tar.zst"}},
		{name: "a rooted upload's own rooted root, which holds no manifest, with the flag", allow: true,
			ms:      []*manifest.Manifest{{UploadID: "u1", Bucket: "b", Prefix: "/p", Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}}}},
			stored:  storedTags2770("/p/uploads/u1/shard-0/chunk-0.tar.zst"),
			outside: []string{"/p/uploads/u1/shard-0/chunk-0.tar.zst"}},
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
				assert.Equal(t, slices.Contains(tc.outsideKept, key), kept[key].AllowOutsideTags, "%s", key)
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
		kept: &keptObject{Key: "p/notes/x", NamedBy: []string{"u1"}, Reason: "it is in no upload's root", AllowOutsideTags: true}},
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
	assert.ErrorContains(t, err, "--allow-outside-objects tags 1 of them: 1 in no upload's root")
	assert.NotContains(t, err.Error(), "No flag tags")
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
		// list is the LIST scope of the role, "" for any.
		list string
		// kept is the key kept, "" for none, flag whether the flag tags it,
		// and why how its reason starts.
		kept, why string
		flag      bool
	}{
		{name: "another upload's copy", prefix: "a//b", m: direct("a//b", "u2", "uploads/u1/files/notes/x"),
			stored: []string{"a/b/uploads/u1/files/notes/x"}, kept: "a/b/uploads/u1/files/notes/x",
			why: "it is in s3://b/a/b/uploads/u1/, the root of an upload in another dataset's uploads/ tree"},
		// The #2777 review, round 7, finding 1: the upload's root under the
		// prefix cleaned was taken as its own, unjudged, so a version
		// planted at the ID of an upload to s3://b/x/y still storing, with
		// no manifest yet, had its files tagged with no flag.
		{name: "the upload's own copy", prefix: "a//b", m: direct("a//b", "u1", "uploads/u1/files/notes/x"),
			stored: []string{"a/b/uploads/u1/files/notes/x"}, kept: "a/b/uploads/u1/files/notes/x", flag: true,
			why: "it is in s3://b/a/b/uploads/u1/, the root of upload u1 under the prefix with its // or . or .. " +
				"collapsed, which holds no manifest"},
		{name: "the upload's own file under the prefix cleaned", prefix: "x//y",
			m: direct("x//y", "V", "x/y/uploads/V/files/a.txt"), stored: []string{"x/y/uploads/V/files/a.txt"},
			kept: "x/y/uploads/V/files/a.txt", flag: true,
			why: "it is in s3://b/x/y/uploads/V/, the root of upload V under the prefix with its // or . or .. " +
				"collapsed, which holds no manifest"},
		{name: "the upload's own file under the prefix cleaned, whose root holds a manifest", prefix: "x//y",
			m:      direct("x//y", "V", "x/y/uploads/V/files/a.txt"),
			stored: []string{"x/y/uploads/V/files/a.txt", "x/y/uploads/V/manifest.json.gz"},
			kept:   "x/y/uploads/V/files/a.txt",
			why:    "the object there may be another upload's (one is stored at x/y/uploads/V/)"},
		{name: "the upload's own file under the prefix cleaned, whose root S3 denies listing", prefix: "x//y",
			m: direct("x//y", "V", "x/y/uploads/V/files/a.txt"), stored: []string{"x/y/uploads/V/files/a.txt"},
			list: "x//", kept: "x/y/uploads/V/files/a.txt", flag: true,
			why: "it is in s3://b/x/y/uploads/V/, the root of upload V under the prefix with its // or . or .. " +
				"collapsed, and S3 denied listing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := []*manifest.Manifest{tc.m}
			objects := dataObjectKeys(ms, tc.prefix)
			var keys []string
			for _, o := range objects {
				keys = append(keys, o.key)
			}
			require.Subset(t, keys, tc.stored[:1], "the manifest names, or copies, %v", tc.stored[:1])
			for _, allow := range []bool{false, true} {
				f := &fakeTagging{tags: storedTags2770(tc.stored...)}
				judged, outside := judgeTaggedOutside(context.Background(), scopedTagging{fakeTagging: f, list: tc.list}, "b",
					tc.prefix, ms, nil, objects, allow)
				kept := taggingKept(judged)
				assert.Empty(t, f.puts)
				if tc.kept == "" {
					assert.Empty(t, kept)
					continue
				}
				if allow && tc.flag {
					assert.Empty(t, kept, "the flag tags it")
					assert.Equal(t, []string{tc.kept}, outside, "and names it")
					continue
				}
				if !assert.Contains(t, kept, tc.kept, "allow %v", allow) {
					continue
				}
				assert.Equal(t, tc.flag, kept[tc.kept].AllowOutsideTags, "allow %v: %s", allow, kept[tc.kept].Reason)
				assert.True(t, strings.HasPrefix(kept[tc.kept].Reason, tc.why), "allow %v: %s", allow, kept[tc.kept].Reason)
			}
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
// compaction, are tagged as before. The #2777 review, round 4, finding 2: the
// last is tagged only with --allow-outside-objects, as a planted manifest can
// claim a compaction.
func TestJudgeTaggedOutside_JudgesByTheNamingUploadsRoots(t *testing.T) {
	m := func(id string, keys ...string) *manifest.Manifest { return chunkedManifest2770("p", id, keys...) }
	compacted := m("v3", "uploads/v0/shard-0/chunk-0.tar.zst", "uploads/v3/shard-0/chunk-0.tar.zst")
	compacted.Compaction = &manifest.CompactionRecord{CargoshipVersion: "0.55.0"}
	for _, tc := range []struct {
		name   string
		ms     []*manifest.Manifest
		stored map[string]map[string]string
		// kept is the key of the one object kept, by named by, why.
		kept, by, why string
	}{
		{name: "an orphan in another upload's root",
			ms: []*manifest.Manifest{m("u1", "uploads/u1/shard-0/chunk-0.tar.zst"),
				m("u2", "uploads/u2/shard-0/chunk-0.tar.zst", "uploads/u1/shard-0/chunk-orphan.tar.zst")},
			stored: storedTags2770("p/uploads/u1/manifest.json.gz", "p/uploads/u1/shard-0/chunk-0.tar.zst",
				"p/uploads/u1/shard-0/chunk-orphan.tar.zst", "p/uploads/u2/manifest.json.gz", "p/uploads/u2/shard-0/chunk-0.tar.zst"),
			kept: "p/uploads/u1/shard-0/chunk-orphan.tar.zst", by: "u2",
			why: "the object there may be another upload's (one is stored at p/uploads/u1/)"},
		{name: "an incremental chain's chunk in an earlier version's root",
			ms: []*manifest.Manifest{m("v1", "uploads/v1/shard-0/chunk-0.tar.zst"),
				m("v2", "uploads/v1/shard-0/chunk-0.tar.zst", "uploads/v2/shard-0/chunk-0.tar.zst")},
			stored: storedTags2770("p/uploads/v1/manifest.json.gz", "p/uploads/v1/shard-0/chunk-0.tar.zst",
				"p/uploads/v2/manifest.json.gz", "p/uploads/v2/shard-0/chunk-0.tar.zst")},
		{name: "a pruned version's chunk", ms: []*manifest.Manifest{compacted},
			stored: storedTags2770("p/uploads/v0/shard-0/chunk-0.tar.zst", "p/uploads/v3/manifest.json.gz", "p/uploads/v3/shard-0/chunk-0.tar.zst"),
			kept:   "p/uploads/v0/shard-0/chunk-0.tar.zst", by: "v3",
			why: "its root, s3://b/p/uploads/v0/, holds no manifest: it may be the chunk of an upload still storing"},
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
			assert.Equal(t, []string{tc.by}, kept[tc.kept].NamedBy)
			assert.True(t, strings.HasPrefix(kept[tc.kept].Reason, tc.why), "%s", kept[tc.kept].Reason)
		})
	}
}

// TestJudgeTaggedOutside_KeepsANestedDatasetsUploadWithNoManifest pins #2777
// review, 4: with --allow-outside-objects, an object in the uploads/<id>/ of
// a dataset inside the prefix whose root holds no manifest, as a run still
// storing it has none yet (#1691), was taken for one in no upload's root and
// tagged, though the flag promises never to tag another upload's. Round 3:
// it is kept, flag or not, whatever that dataset's other roots hold, and so
// is one in an upload-shaped root of the prefix's own parent, as a genuine
// chunk a balance before #1637 stored under the prefix "uploads", at
// uploads/<id>/… (#2769), is: what is stored there can't be told apart from
// another upload's, so it is left untransitioned, for the operator to tag by
// hand once checked.
func TestJudgeTaggedOutside_KeepsANestedDatasetsUploadWithNoManifest(t *testing.T) {
	const nested = "p/sub/uploads/n1/shard-0/chunk-0.tar.zst"
	ms := []*manifest.Manifest{chunkedManifest2770("p", "u1", "sub/uploads/n1/shard-0/chunk-0.tar.zst")}
	for _, tc := range []struct {
		name, prefix, key string
		ms                []*manifest.Manifest
		stored            []string
	}{
		{name: "a nested dataset's upload, another root of whose tree holds a manifest", prefix: "p", key: nested, ms: ms,
			stored: []string{nested, "p/sub/uploads/n0/manifest.json.gz"}},
		{name: "a nested tree no root of which holds a manifest", prefix: "p", key: nested, ms: ms, stored: []string{nested}},
		{name: "a balance's chunk before #1637 under the prefix uploads", prefix: "uploads",
			// At its prior key, in the upload-shaped uploads/u3/ of the
			// bucket root, the prefix's parent (#2769).
			key:    "uploads/u3/shard-0/chunk-rebalance-0.tar.zst",
			ms:     []*manifest.Manifest{chunkedManifest2770("uploads", "u3", "uploads/u3/shard-0/chunk-rebalance-0.tar.zst")},
			stored: []string{"uploads/u3/shard-0/chunk-rebalance-0.tar.zst"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := tc.key[:strings.Index(tc.key, "/shard-0/")+1]
			for _, allow := range []bool{false, true} {
				f := &fakeTagging{tags: storedTags2770(tc.stored...)}
				judged, outside := judgeTaggedOutside(context.Background(), f, "b", tc.prefix, tc.ms, nil,
					dataObjectKeys(tc.ms, tc.prefix), allow)
				assert.Empty(t, outside, "allow %v: never tagged", allow)
				require.Len(t, judged, 1)
				require.NotNil(t, judged[0].kept, "allow %v", allow)
				assert.Equal(t, tc.key, judged[0].kept.at())
				assert.True(t, strings.HasPrefix(judged[0].kept.Reason, "it is in s3://b/"+root+", the root of an "+
					"upload in another dataset's uploads/ tree"), "allow %v: %s", allow, judged[0].kept.Reason)
				assert.Contains(t, judged[0].kept.Reason, "a genuine chunk a balance --execute before #1637 stored")
				assert.False(t, judged[0].kept.AllowOutsideTags)
				assert.Empty(t, f.puts)
			}
		})
	}
}

// TestJudgeTaggedOutside_JudgesEverySpellingOfAnUploadsRoot pins the #2777
// review, round 2, finding 3: with --allow-outside-objects, an object in the
// root of an upload that holds no manifest yet, as a run still storing it
// has saved none (#1691), was kept only in a dataset's tree inside the
// prefix as typed. In the root of a nested dataset spelled under the prefix
// with its // or . or .. collapsed, of a sibling dataset another key of it
// is placed in (a prior key the recorded prefix and bucket place, #2769), or
// of either rooted, as a release before v0.44.0 stored s3://b//q, it was
// taken for one in no upload's root and tagged. Round 3: in an upload's
// root of any tree but the prefix's own, by any spelling of its key
// (manifest.UploadRootsOf), it is kept, flag or not, with no LIST, whatever
// that tree's other roots hold.
func TestJudgeTaggedOutside_JudgesEverySpellingOfAnUploadsRoot(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		// o is the object the manifest of u1 names, stored only at at.
		o      dataObject
		at     string
		stored []string
		// root is the upload root it is kept in.
		root string
	}{
		{name: "a nested dataset's root, under the prefix with its // collapsed", prefix: "a//b",
			o:      dataObject{key: "a//b/uploads/u1/shard-0/chunk-0.tar.zst", alts: []string{"a/b/sub/uploads/x/shard-0/chunk-0.tar.zst"}},
			at:     "a/b/sub/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"a//b/sub/uploads/u5/manifest.json.gz"},
			root:   "a/b/sub/uploads/x/"},
		{name: "a nested dataset's root, its manifests stored rooted", prefix: "p",
			o:      dataObject{key: "p/uploads/u1/shard-0/chunk-0.tar.zst", alts: []string{"p/sub/uploads/x/shard-0/chunk-0.tar.zst"}},
			at:     "p/sub/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"/p/sub/uploads/u5/manifest.json.gz"},
			root:   "p/sub/uploads/x/"},
		{name: "a sibling dataset's root, rooted", prefix: "p",
			o:      dataObject{key: "p/uploads/u1/shard-0/chunk-0.tar.zst", alts: []string{"/q/uploads/x/shard-0/chunk-0.tar.zst"}},
			at:     "/q/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"q/uploads/u5/manifest.json.gz"},
			root:   "/q/uploads/x/"},
		{name: "a sibling dataset's root, at a prior key", prefix: "p",
			o: dataObject{key: "p/uploads/u1/shard-0/chunk-0.tar.zst", alts: []string{"q/uploads/x/shard-0/chunk-0.tar.zst"},
				prior: "q/uploads/x/shard-0/chunk-0.tar.zst"},
			at:     "q/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"q/uploads/u5/manifest.partial.json.gz"},
			root:   "q/uploads/x/"},
		{name: "a root of a tree that holds no manifest", prefix: "p",
			o: dataObject{key: "p/uploads/u1/shard-0/chunk-0.tar.zst", alts: []string{"q/uploads/x/shard-0/chunk-0.tar.zst"},
				prior: "q/uploads/x/shard-0/chunk-0.tar.zst"},
			at:     "q/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"q/uploads/u5/notes.txt"},
			root:   "q/uploads/x/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.o.by = []string{"u1"}
			ms := []*manifest.Manifest{chunkedManifest2770(tc.prefix, "u1", "uploads/u1/shard-0/chunk-0.tar.zst")}
			for _, allow := range []bool{true, false} {
				f := &fakeTagging{tags: storedTags2770(append([]string{tc.at}, tc.stored...)...)}
				judged, outside := judgeTaggedOutside(context.Background(), f, "b", tc.prefix, ms, nil, []dataObject{tc.o}, allow)
				require.Len(t, judged, 1)
				assert.Empty(t, outside, "allow %v: the flag never tags it", allow)
				require.NotNil(t, judged[0].kept, "allow %v", allow)
				assert.False(t, judged[0].kept.AllowOutsideTags)
				assert.True(t, strings.HasPrefix(judged[0].kept.Reason, "it is in s3://b/"+tc.root+", the root of an upload "+
					"in another dataset's uploads/ tree"), "allow %v: %s", allow, judged[0].kept.Reason)
				assert.Zero(t, f.lists, "allow %v: no tree is listed", allow)
				assert.Empty(t, f.puts)
			}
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
	assert.True(t, k.AllowOutsideTags)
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

// directManifest2770 is a manifest of a direct upload id under prefix naming
// keys as its files.
func directManifest2770(prefix, id string, keys ...string) *manifest.Manifest {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: prefix, SourcePath: "/src"}
	for _, k := range keys {
		m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + k[strings.LastIndex(k, "/files/")+len("/files/"):],
			S3Key: k, Size: 1})
	}
	return m
}

// TestJudgeTaggedOutside_ADeniedListMakesNoDifference pins the #2777
// review, round 3: an object in the root of an upload of another dataset's
// uploads/ tree was judged by LISTs of that tree, so S3's refusal of one
// kept it where a permitted one had --allow-outside-objects tag it, as in
// no upload's root, when no root of the tree held a manifest. It is judged
// by its key alone now, and kept, flag or not, for the same reason whatever
// S3 allows and the tree holds.
func TestJudgeTaggedOutside_ADeniedListMakesNoDifference(t *testing.T) {
	const nested = "p/sub/uploads/n1/shard-0/chunk-0.tar.zst"
	ms := []*manifest.Manifest{chunkedManifest2770("p", "u1", "sub/uploads/n1/shard-0/chunk-0.tar.zst")}
	var reasons []string
	for _, stored := range [][]string{{nested}, {nested, "p/sub/uploads/n0/manifest.json.gz"}} {
		for _, denied := range []bool{false, true} {
			for _, allow := range []bool{false, true} {
				name := fmt.Sprintf("stored %v, LISTs denied %v, allow %v", stored, denied, allow)
				f := &fakeTagging{tags: storedTags2770(stored...)}
				var api objectTaggingAPI = f
				if denied {
					api = unlistedTagging{f}
				}
				judged, outside := judgeTaggedOutside(context.Background(), api, "b", "p", ms, nil, dataObjectKeys(ms, "p"), allow)
				assert.Empty(t, outside, "%s: never tagged", name)
				require.Len(t, judged, 1)
				require.NotNil(t, judged[0].kept, name)
				reasons = append(reasons, judged[0].kept.Reason)
			}
		}
	}
	for _, r := range reasons[1:] {
		assert.Equal(t, reasons[0], r)
	}
	assert.True(t, strings.HasPrefix(reasons[0], "it is in s3://b/p/sub/uploads/n1/, the root of an upload in another "+
		"dataset's uploads/ tree"), reasons[0])
	assert.Contains(t, reasons[0], "billed at its storage class until it is removed, or tagged by hand once checked")
}

// TestJudgeTaggedOutside_JudgesEveryStoredKey pins the #2777 review, round
// 3: only the first key S3 was found to store an object at was judged, so
// one stored at its key, in the naming upload's root, was tagged though S3
// stores it too at another key of it, in the root of an upload of a dataset
// nested in the prefix. Every key it is stored at is judged now, the worst
// deciding: its other keys (its pre-#1012 twin, its prior key, its rooted
// twin). Round 5, finding 2: a direct file's copy that a resume kept under
// the prefix with its // or . or .. collapsed decided the file's verdict
// too, though the file is tagged only at its own key and the copy is judged
// as an object of its own (copyRoot): a file in its own root was kept for
// its copy, and kept_objects named the copy twice. The copy is judged once,
// as itself.
func TestJudgeTaggedOutside_JudgesEveryStoredKey(t *testing.T) {
	t.Run("another key in a nested dataset's root", func(t *testing.T) {
		const key = "p/uploads/u1/shard-0/chunk-0.tar.zst"
		const alt = "p/sub/uploads/n1/shard-0/chunk-0.tar.zst"
		o := dataObject{key: key, alts: []string{"p//uploads/u1/shard-0/chunk-0.tar.zst", alt}, prior: alt, by: []string{"u1"}}
		ms := []*manifest.Manifest{chunkedManifest2770("p", "u1", "uploads/u1/shard-0/chunk-0.tar.zst")}
		for _, allow := range []bool{false, true} {
			f := &fakeTagging{tags: storedTags2770(key, alt, "p/uploads/u1/manifest.json.gz")}
			judged, outside := judgeTaggedOutside(context.Background(), f, "b", "p", ms, nil, []dataObject{o}, allow)
			assert.Empty(t, outside, "allow %v", allow)
			require.Len(t, judged, 1)
			require.NotNil(t, judged[0].kept, "allow %v: stored at %s too", allow, alt)
			assert.Contains(t, judged[0].kept.Reason, "s3://b/"+alt)
			assert.Empty(t, judged[0].kept.StoredAt, "found at its key")
			assert.Empty(t, f.puts)
		}
		f := &fakeTagging{tags: storedTags2770(key, "p/uploads/u1/manifest.json.gz")}
		judged, _ := judgeTaggedOutside(context.Background(), f, "b", "p", ms, nil, []dataObject{o}, false)
		require.Len(t, judged, 1)
		assert.Nil(t, judged[0].kept, "stored at its key alone, it is tagged")
	})
	t.Run("a direct file's copy in another dataset's root", func(t *testing.T) {
		const file, copied = "a//b/uploads/u1/files/notes/x", "a/b/uploads/u1/files/notes/x"
		ms := []*manifest.Manifest{directManifest2770("a//b", "u2", "uploads/u1/files/notes/x")}
		for _, allow := range []bool{false, true} {
			f := &fakeTagging{tags: storedTags2770(file, copied)}
			judged, outside := judgeTaggedOutside(context.Background(), f, "b", "a//b", ms, nil, dataObjectKeys(ms, "a//b"), allow)
			assert.Empty(t, f.puts)
			var keptKeys []string
			for _, o := range judged {
				if o.kept != nil {
					keptKeys = append(keptKeys, o.kept.Key)
					if o.kept.Key != copied {
						assert.NotContains(t, o.kept.Reason, copied, "allow %v: only the copy's own entry names it", allow)
					}
				}
			}
			if allow {
				assert.Equal(t, []string{file}, outside, "the file, in its own root, which holds no manifest, is tagged")
				assert.Equal(t, []string{copied}, keptKeys, "the copy is kept, and named once")
				continue
			}
			assert.Empty(t, outside)
			assert.ElementsMatch(t, []string{file, copied}, keptKeys, "each is kept on its own, once")
			kept := taggingKept(judged)
			assert.True(t, kept[file].AllowOutsideTags, "its own root decides the file: %s", kept[file].Reason)
			assert.False(t, kept[copied].AllowOutsideTags, "no flag tags the copy: %s", kept[copied].Reason)
		}
	})
	// Round 7, finding 1: the copy, in the upload's root under the prefix
	// cleaned, which holds no manifest, is tagged only with the flag; the
	// upload's own manifest, in its root under the prefix as typed, doesn't
	// keep it.
	t.Run("a direct file's copy in its upload's root there", func(t *testing.T) {
		const file, copied = "a//b/uploads/u1/files/notes/x", "a/b/uploads/u1/files/notes/x"
		ms := []*manifest.Manifest{directManifest2770("a//b", "u1", "uploads/u1/files/notes/x")}
		for _, allow := range []bool{false, true} {
			f := &fakeTagging{tags: storedTags2770(file, copied, "a//b/uploads/u1/manifest.json.gz")}
			judged, outside := judgeTaggedOutside(context.Background(), f, "b", "a//b", ms, nil, dataObjectKeys(ms, "a//b"), allow)
			kept := taggingKept(judged)
			if allow {
				assert.Equal(t, []string{copied}, outside, "the flag tags the copy")
				assert.Empty(t, kept, "and the file is the upload's")
				continue
			}
			assert.Empty(t, outside)
			require.Len(t, kept, 1, "the file is the upload's")
			require.Contains(t, kept, copied)
			assert.True(t, kept[copied].AllowOutsideTags, "%s", kept[copied].Reason)
			assert.True(t, strings.HasPrefix(kept[copied].Reason, "it is in s3://b/a/b/uploads/u1/, the root of upload u1 "+
				"under the prefix with its // or . or .. collapsed, which holds no manifest"), kept[copied].Reason)
		}
	})
}

// TestJudgeTaggedOutside_KeepsAnObjectAnotherOfWhoseKeysS3Denies pins the
// #2777 review, round 4, finding 3: a read of the tags at another key of an
// object that S3 denied was taken as not stored there, as
// manifest.ReadAtAlternates takes it, and the object tagged. A policy that
// grants s3:ListBucket but denies s3:GetObjectTagging on another dataset's
// uploads/ hid a key of it stored there. A denial keeps it now, naming the
// key, and only NotFound means not stored. That holds, too, for its own key
// when it was found at another (the request that found it took the denial
// there as a miss). Round 5, finding 1: S3 denies a read of a missing key
// too, where the caller's s3:ListBucket doesn't reach, so
// --allow-outside-objects, with which the operator vouches for it, reads a
// denial as not stored, and the reason names the flag.
func TestJudgeTaggedOutside_KeepsAnObjectAnotherOfWhoseKeysS3Denies(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	const own = "p/uploads/u1/shard-0/chunk-0.tar.zst"
	const nested = "p/sub/uploads/n1/shard-0/chunk-0.tar.zst"
	ms := []*manifest.Manifest{chunkedManifest2770("p", "u1", "uploads/u1/shard-0/chunk-0.tar.zst")}
	for _, tc := range []struct {
		name    string
		o       dataObject
		stored  []string
		getErrs map[string]error
		// kept is the key whose read S3 denied, or "" when it is tagged.
		kept string
	}{
		{name: "another key denied", o: dataObject{key: own, alts: []string{nested}, prior: nested, by: []string{"u1"}},
			stored: []string{own}, getErrs: map[string]error{nested: denied}, kept: nested},
		{name: "another key not found", o: dataObject{key: own, alts: []string{nested}, prior: nested, by: []string{"u1"}},
			stored: []string{own}},
		{name: "its key denied, found at another", o: dataObject{key: nested, alts: []string{own}, by: []string{"u1"}},
			stored: []string{own}, getErrs: map[string]error{nested: denied}, kept: nested},
		{name: "its key not found, found at another", o: dataObject{key: nested, alts: []string{own}, by: []string{"u1"}},
			stored: []string{own}},
	} {
		for _, allow := range []bool{false, true} {
			name := fmt.Sprintf("%s, allow %v", tc.name, allow)
			f := &fakeTagging{tags: storedTags2770(append(tc.stored, "p/uploads/u1/manifest.json.gz")...), getErrs: tc.getErrs}
			judged, outside := judgeTaggedOutside(context.Background(), f, "b", "p", ms, nil, []dataObject{tc.o}, allow)
			require.Len(t, judged, 1, name)
			assert.Empty(t, f.puts, name)
			if tc.kept == "" {
				assert.Empty(t, outside, name)
				assert.Nil(t, judged[0].kept, "%s: tagged", name)
				continue
			}
			if allow {
				assert.Nil(t, judged[0].kept, "%s: the flag tags it", name)
				assert.Equal(t, []string{own}, outside, "%s: and names it", name)
				continue
			}
			if !assert.NotNil(t, judged[0].kept, "%s: kept", name) {
				continue
			}
			assert.True(t, judged[0].kept.AllowOutsideTags, "%s: the flag tags it", name)
			assert.True(t, strings.HasPrefix(judged[0].kept.Reason, "can't tell whether it is also stored at "+
				strconv.Quote("s3://b/"+tc.kept)+": S3 denied"), "%s: %s", name, judged[0].kept.Reason)
			assert.Contains(t, judged[0].kept.Reason, "--allow-outside-objects", name)
		}
	}
}

// methodNotAllowed2777 is the error the SDK returns for a read of the tags
// of a key S3 answers 405 MethodNotAllowed, with x-amz-delete-marker: true
// when marker is, as for one whose current version is a delete marker.
func methodNotAllowed2777(marker bool) error {
	h := http.Header{}
	if marker {
		h.Set("x-amz-delete-marker", "true")
	}
	return &smithy.OperationError{ServiceID: "S3", OperationName: "GetObjectTagging", Err: &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusMethodNotAllowed, Header: h}},
			Err: &smithy.GenericAPIError{Code: "MethodNotAllowed",
				Message: "The specified method is not allowed against this resource."},
		}}}
}

// TestJudgeTaggedOutside_TagsAnObjectWhoseOtherKeyIsADeleteMarker pins the
// #2777 review, round 6, finding 1: in a versioned bucket, a read of the
// tags of a key whose current version is a delete marker is answered 405
// MethodNotAllowed with x-amz-delete-marker: true. storedAt kept the object
// for it, flag or not, so an object whose prior key or twin was deleted
// since, as a balance deletes the prior key, was kept every run, and every
// run exited 1. That answer means not stored now; any other 405 keeps it.
func TestJudgeTaggedOutside_TagsAnObjectWhoseOtherKeyIsADeleteMarker(t *testing.T) {
	const own = "p/uploads/u1/shard-0/chunk-0.tar.zst"
	const prior = "p/sub/uploads/n1/shard-0/chunk-0.tar.zst"
	ms := []*manifest.Manifest{chunkedManifest2770("p", "u1", "uploads/u1/shard-0/chunk-0.tar.zst")}
	o := dataObject{key: own, alts: []string{prior}, prior: prior, by: []string{"u1"}}
	for _, marker := range []bool{true, false} {
		f := &fakeTagging{tags: storedTags2770(own, "p/uploads/u1/manifest.json.gz"),
			getErrs: map[string]error{prior: methodNotAllowed2777(marker)}}
		judged, outside := judgeTaggedOutside(context.Background(), f, "b", "p", ms, nil, []dataObject{o}, false)
		assert.Empty(t, outside, "marker %v", marker)
		require.Len(t, judged, 1)
		if marker {
			assert.Nil(t, judged[0].kept, "a delete marker at its prior key: tagged with no flag")
			continue
		}
		require.NotNil(t, judged[0].kept, "any other 405 keeps it")
		assert.False(t, judged[0].kept.AllowOutsideTags)
		assert.Contains(t, judged[0].kept.Reason, "can't tell whether it is also stored at "+strconv.Quote("s3://b/"+prior))
	}
}

// scopedTagging is a fakeTagging behind a role whose s3:GetObjectTagging
// reaches keys under scope alone, when it is set, so S3 denies a read of the
// tags of any other key, stored or not; and whose s3:ListBucket reaches
// prefixes under list alone, when it is set.
type scopedTagging struct {
	*fakeTagging
	scope, list string
}

func (s scopedTagging) GetObjectTagging(ctx context.Context, in *s3.GetObjectTaggingInput, opts ...func(*s3.Options)) (*s3.GetObjectTaggingOutput, error) {
	if s.scope != "" && !strings.HasPrefix(aws.ToString(in.Key), s.scope) {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	}
	return s.fakeTagging.GetObjectTagging(ctx, in, opts...)
}

func (s scopedTagging) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if s.list != "" && !strings.HasPrefix(aws.ToString(in.Prefix), s.list) {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	}
	return s.fakeTagging.ListObjectsV2(ctx, in, opts...)
}

// TestJudgeTaggedOutside_ListsEverySpellingOfARoot pins the #2777 review,
// round 7, finding 2: holding returned at the first root whose LIST failed,
// as manifest.StoredUploads.Holding does. Under a role whose s3:ListBucket
// reaches x/* alone, S3 denied the LIST of the rooted spelling's root,
// /x//y/uploads/u1/, before the root under the prefix cleaned,
// x/y/uploads/u1/, was listed. So a chunk in u1's root under x//y, which a
// version planted at u9 names, read as in a root S3 denied listing, and
// --allow-outside-objects tagged it, though x/y/uploads/u1/ holds the
// manifest of the x/y dataset's u1. Every spelling is listed now: one that
// holds a manifest keeps it, flag or not, and a denial is reported only
// when none does.
func TestJudgeTaggedOutside_ListsEverySpellingOfARoot(t *testing.T) {
	const chunk = "x//y/uploads/u1/shard-0/chunk-0.tar.zst"
	ms := []*manifest.Manifest{chunkedManifest2770("x//y", "u9", "uploads/u1/shard-0/chunk-0.tar.zst")}
	objects := dataObjectKeys(ms, "x//y")
	require.Len(t, objects, 1)
	require.Equal(t, chunk, objects[0].key)
	for _, held := range []bool{true, false} {
		for _, allow := range []bool{false, true} {
			stored := []string{chunk, "x//y/uploads/u9/manifest.json.gz"}
			if held {
				stored = append(stored, "x/y/uploads/u1/manifest.json.gz")
			}
			f := scopedTagging{fakeTagging: &fakeTagging{tags: storedTags2770(stored...)}, list: "x/"}
			judged, outside := judgeTaggedOutside(context.Background(), f, "b", "x//y", ms, nil, objects, allow)
			assert.Empty(t, f.puts)
			require.Len(t, judged, 1)
			if !held {
				if allow {
					assert.Equal(t, []string{chunk}, outside, "no spelling holds a manifest: the flag tags it")
					assert.Nil(t, judged[0].kept)
					continue
				}
				require.NotNil(t, judged[0].kept)
				assert.True(t, judged[0].kept.AllowOutsideTags, "%s", judged[0].kept.Reason)
				assert.Contains(t, judged[0].kept.Reason, "S3 denied listing a root it is in")
				continue
			}
			assert.Empty(t, outside, "allow %v", allow)
			require.NotNil(t, judged[0].kept, "allow %v: x/y/uploads/u1/ holds a manifest", allow)
			assert.False(t, judged[0].kept.AllowOutsideTags, "allow %v: %s", allow, judged[0].kept.Reason)
			assert.Equal(t, "the object there may be another upload's (one is stored at x/y/uploads/u1/)",
				judged[0].kept.Reason, "allow %v", allow)
		}
	}
}

// TestJudgeTaggedOutside_TagsUnderAScopedRoleWithTheFlag pins the #2777
// review, round 5, finding 1: under a role whose s3:ListBucket covers
// s3:prefix p/* alone, S3 answers a read of a missing key outside it 403,
// not 404, so each probe of the rooted twin, /p/uploads/<id>/…, of an
// upload that records the rooted prefix /p was denied, every such object
// kept, and every run exited 1, flag or not. Without the flag it is still
// kept, naming the flag; with it the denial reads as not stored, and it is
// tagged. An alternate S3 stores in another dataset's root keeps it with
// the flag too.
func TestJudgeTaggedOutside_TagsUnderAScopedRoleWithTheFlag(t *testing.T) {
	ms := []*manifest.Manifest{{UploadID: "u1", Bucket: "b", Prefix: "/p",
		Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}}}}
	objects := dataObjectKeys(ms, "p")
	require.Len(t, objects, 1)
	o := objects[0]
	var stored, denied string
	for _, k := range append([]string{o.key}, o.alts...) {
		switch {
		case strings.HasPrefix(k, "p/uploads/u1/"):
			stored = k
		case strings.HasPrefix(k, "/p/"):
			denied = k
		}
	}
	require.NotEmpty(t, stored, "%+v", o)
	require.NotEmpty(t, denied, "a rooted twin: %+v", o)
	for _, allow := range []bool{false, true} {
		f := &fakeTagging{tags: storedTags2770(stored, "p/uploads/u1/manifest.json.gz")}
		judged, outside := judgeTaggedOutside(context.Background(), scopedTagging{fakeTagging: f, scope: "p/"}, "b", "p", ms, nil, objects, allow)
		require.Len(t, judged, 1)
		if allow {
			assert.Nil(t, judged[0].kept, "the flag tags it")
			assert.Equal(t, []string{stored}, outside, "and names it")
			continue
		}
		require.NotNil(t, judged[0].kept, "kept without the flag")
		assert.True(t, judged[0].kept.AllowOutsideTags)
		assert.True(t, strings.HasPrefix(judged[0].kept.Reason, "can't tell whether it is also stored at "+
			strconv.Quote("s3://b/"+denied)+": S3 denied"), judged[0].kept.Reason)
		assert.Contains(t, judged[0].kept.Reason, "--allow-outside-objects")
		assert.Contains(t, keptSummary("b", "p", []keptObject{*judged[0].kept}), "--allow-outside-objects tags 1 of them: 1 that S3 denied")
	}

	// A key of it S3 stores in another dataset's root keeps it, flag or not.
	const nested = "p/sub/uploads/n1/shard-0/chunk-0.tar.zst"
	o.alts = append(o.alts, nested)
	f := &fakeTagging{tags: storedTags2770(stored, nested, "p/uploads/u1/manifest.json.gz")}
	judged, outside := judgeTaggedOutside(context.Background(), scopedTagging{fakeTagging: f, scope: "p/"}, "b", "p", ms, nil, []dataObject{o}, true)
	assert.Empty(t, outside)
	require.Len(t, judged, 1)
	require.NotNil(t, judged[0].kept, "stored at %s too", nested)
	assert.False(t, judged[0].kept.AllowOutsideTags)
	assert.Contains(t, judged[0].kept.Reason, "s3://b/"+nested)
}

// TestJudgeTaggedOutside_TagsWhereS3DeniesARootsListingOnlyWithTheFlag pins
// the #2777 review, round 6, finding 2: a role whose s3:ListBucket is
// scoped to p/* is denied each LIST of a rooted root, /p/uploads/<id>/, and
// a role scoped elsewhere that of a root under the prefix, so whether a
// manifest is stored there couldn't be told, and the object was kept
// whatever the flags, though the help says the flag tags what S3 denies
// CargoShip. It is kept without the flag, naming it, and tagged with it.
func TestJudgeTaggedOutside_TagsWhereS3DeniesARootsListingOnlyWithTheFlag(t *testing.T) {
	for _, tc := range []struct {
		name, list, stored string
		ms                 []*manifest.Manifest
	}{
		{name: "a rooted root", list: "p/", stored: "/p/uploads/u1/shard-0/chunk-0.tar.zst",
			ms: []*manifest.Manifest{{UploadID: "u1", Bucket: "b", Prefix: "/p",
				Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}}}}},
		{name: "a root of the prefix's own", list: "q/", stored: "p/uploads/u1/shard-0/chunk-0.tar.zst",
			ms: []*manifest.Manifest{chunkedManifest2770("p", "u2", "uploads/u1/shard-0/chunk-0.tar.zst")}},
	} {
		for _, allow := range []bool{false, true} {
			name := fmt.Sprintf("%s, allow %v", tc.name, allow)
			objects := dataObjectKeys(tc.ms, "p")
			require.Len(t, objects, 1, name)
			f := &fakeTagging{tags: storedTags2770(tc.stored)}
			judged, outside := judgeTaggedOutside(context.Background(), scopedTagging{fakeTagging: f, list: tc.list}, "b", "p",
				tc.ms, nil, objects, allow)
			require.Len(t, judged, 1, name)
			if allow {
				assert.Nil(t, judged[0].kept, "%s: the flag tags it", name)
				assert.Equal(t, []string{tc.stored}, outside, "%s: and names it", name)
				continue
			}
			if !assert.NotNil(t, judged[0].kept, "%s: kept without the flag", name) {
				continue
			}
			assert.True(t, judged[0].kept.AllowOutsideTags, "%s: %s", name, judged[0].kept.Reason)
			assert.Contains(t, judged[0].kept.Reason, "S3 denied listing", name)
			assert.Contains(t, judged[0].kept.Reason, "--allow-outside-objects tags it", name)
		}
	}
}

// TestJudgeTaggedOutside_KeepsAnObjectInThePrefixsRootedTrees pins the #2777
// review, round 3, as #2773 takes them (#2769 review, round 5, finding 1):
// the prefix's rooted trees, /p/uploads/ and /p//uploads/, where a release
// before v0.44.0 stored the dataset at s3://b//p and its sync's (#2141,
// #2545), aren't the prefix's own. A version planted under the prefix that
// names an object in a root there that holds no manifest could have it
// taken for a pruned ancestor's, with a compaction it claims, or for one
// the flag tags. It is in an upload root of another tree, which no flag
// tags, compaction or not.
func TestJudgeTaggedOutside_KeepsAnObjectInThePrefixsRootedTrees(t *testing.T) {
	for _, tree := range []string{"/p/uploads/", "/p//uploads/"} {
		at := tree + "u0/shard-0/chunk-0.tar.zst"
		o := dataObject{key: "p/uploads/u1/shard-0/chunk-0.tar.zst", alts: []string{at}, by: []string{"u1"}}
		for _, compacted := range []bool{false, true} {
			for _, allow := range []bool{false, true} {
				name := fmt.Sprintf("%s, compaction %v, allow %v", tree, compacted, allow)
				m := chunkedManifest2770("p", "u1", "uploads/u1/shard-0/chunk-0.tar.zst")
				if compacted {
					m.Compaction = &manifest.CompactionRecord{CargoshipVersion: "0.55.0"}
				}
				f := &fakeTagging{tags: storedTags2770(at)}
				judged, outside := judgeTaggedOutside(context.Background(), f, "b", "p", []*manifest.Manifest{m}, nil,
					[]dataObject{o}, allow)
				assert.Empty(t, outside, name)
				require.Len(t, judged, 1)
				require.NotNil(t, judged[0].kept, name)
				assert.False(t, judged[0].kept.AllowOutsideTags, name)
				assert.True(t, strings.HasPrefix(judged[0].kept.Reason, "it is in s3://b/"+tree+"u0/, the root of an upload in "+
					"another dataset's uploads/ tree"), "%s: %s", name, judged[0].kept.Reason)
			}
		}
	}
}

// TestJudgeTaggedOutside_KeepsARootedUploadsChunkAPlantNames pins the #2777
// review, round 3: a release before v0.44.0 stored upload X of s3://b//p,
// its manifest included, under /p/uploads/X/. A version planted under the
// prefix that records "/p" and names X's chunk had it tagged, whatever the
// flags. At X, the plant's rooted root, /p/uploads/X/, was its own, though
// X's manifest is stored there, not where the plant is read from; at another
// ID, with a compaction it claims, the rooted tree was the prefix's own,
// and X's root, with X's manifest moved away, a pruned ancestor's. Both are
// kept now.
func TestJudgeTaggedOutside_KeepsARootedUploadsChunkAPlantNames(t *testing.T) {
	const chunk = "/p/uploads/X/shard-0/chunk-0.tar.zst"
	plant := func(id string, compaction bool) *manifest.Manifest {
		m := &manifest.Manifest{UploadID: id, Bucket: "b", Prefix: "/p",
			Chunks: []manifest.ChunkEntry{{S3Key: "uploads/X/shard-0/chunk-0.tar.zst"}}}
		if compaction {
			m.Compaction = &manifest.CompactionRecord{CargoshipVersion: "0.55.0"}
		}
		return m
	}
	for _, tc := range []struct {
		name   string
		m      *manifest.Manifest
		stored []string
		why    string
	}{
		{name: "a plant at X", m: plant("X", false), stored: []string{chunk, "/p/uploads/X/manifest.json.gz"},
			why: "the object there may be another upload's (one is stored at /p/uploads/X/)"},
		{name: "a plant at X claiming a compaction", m: plant("X", true), stored: []string{chunk, "/p/uploads/X/manifest.json.gz"},
			why: "the object there may be another upload's (one is stored at /p/uploads/X/)"},
		{name: "a plant at another ID claiming a compaction", m: plant("Y", true), stored: []string{chunk},
			why: "it is in s3://b//p/uploads/X/, the root of an upload in another dataset's uploads/ tree"},
		{name: "a plant at another ID, X's manifest in its root", m: plant("Y", false),
			stored: []string{chunk, "/p/uploads/X/manifest.json.gz"},
			why:    "it is in s3://b//p/uploads/X/, the root of an upload in another dataset's uploads/ tree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := []*manifest.Manifest{tc.m}
			objects := dataObjectKeys(ms, "p")
			require.Len(t, objects, 1)
			for _, allow := range []bool{false, true} {
				f := &fakeTagging{tags: storedTags2770(tc.stored...)}
				judged, outside := judgeTaggedOutside(context.Background(), f, "b", "p", ms, nil, objects, allow)
				assert.Empty(t, outside, "allow %v", allow)
				require.Len(t, judged, 1)
				require.NotNil(t, judged[0].kept, "allow %v: X's chunk must not be tagged", allow)
				assert.Equal(t, chunk, judged[0].kept.at())
				assert.False(t, judged[0].kept.AllowOutsideTags)
				assert.True(t, strings.HasPrefix(judged[0].kept.Reason, tc.why), "allow %v: %s", allow, judged[0].kept.Reason)
				assert.Empty(t, f.puts)
			}
		})
	}
}

// TestJudgeTaggedOutside_KeepsAnInterruptedRootedUploadsChunksAPlantNames
// pins the #2777 review, round 6, finding 3: judgeRootedRoot tagged, with no
// flag, an object in a rooted root that holds no manifest, which
// judgeOwnRoot tags only with it, as an interrupted upload's chunks may yet
// be resumed. An upload a release before v0.44.0 stored for s3://b//p,
// interrupted before it saved a manifest, left its chunks in /p/uploads/Z/;
// a version planted under p recording "/p" at ID Z named them, and an expire
// rule deleted them once tagged. They are kept without the flag now, and the
// flag tags them.
func TestJudgeTaggedOutside_KeepsAnInterruptedRootedUploadsChunksAPlantNames(t *testing.T) {
	chunks := []string{"/p/uploads/Z/shard-0/chunk-0.tar.zst", "/p/uploads/Z/shard-0/chunk-1.tar.zst"}
	ms := []*manifest.Manifest{{UploadID: "Z", Bucket: "b", Prefix: "/p", Chunks: []manifest.ChunkEntry{
		{S3Key: "uploads/Z/shard-0/chunk-0.tar.zst"}, {S3Key: "uploads/Z/shard-0/chunk-1.tar.zst"}}}}
	objects := dataObjectKeys(ms, "p")
	require.Len(t, objects, 2)
	for _, allow := range []bool{false, true} {
		f := &fakeTagging{tags: storedTags2770(chunks...)}
		judged, outside := judgeTaggedOutside(context.Background(), f, "b", "p", ms, nil, objects, allow)
		assert.Empty(t, f.puts)
		kept := taggingKept(judged)
		if allow {
			assert.Empty(t, kept, "the flag tags them")
			assert.Equal(t, chunks, outside, "and names them")
			continue
		}
		assert.Empty(t, outside)
		require.Len(t, kept, 2, "no flag tags none of them")
		for _, c := range chunks {
			require.Contains(t, kept, c)
			assert.True(t, kept[c].AllowOutsideTags, "%s", c)
			assert.True(t, strings.HasPrefix(kept[c].Reason, "its rooted root, s3://b//p/uploads/Z/, holds no manifest"),
				kept[c].Reason)
			assert.Contains(t, kept[c].Reason, "--allow-outside-objects tags it")
		}
		assert.Contains(t, keptSummary("b", "p", []keptObject{*kept[chunks[0]]}), "a naming upload's rooted root")
	}
}

// TestJudgeTaggedOutside_JudgesACopyByEveryUploadThatNamesItsFile pins the
// #2777 review, round 4, finding 1: the copy a resume kept of a direct file
// under the prefix cleaned took only the first naming upload as its own
// (dataObject.by), as dataObjectKeys skipped it once seen. So under x//y,
// with u2 incremental over u1 and read first, u1's file's copy, in u1's
// root under x/y, was judged by u2's roots alone, kept as in another
// dataset's, and a clean bucket exited 1. Every upload whose file it copies
// names it now. Round 7, finding 1: in u1's root under x/y, which holds no
// manifest, it is tagged only with the flag.
func TestJudgeTaggedOutside_JudgesACopyByEveryUploadThatNamesItsFile(t *testing.T) {
	const prefix = "x//y"
	const file, copied = "x//y/uploads/u1/files/f.txt", "x/y/uploads/u1/files/f.txt"
	u1 := directManifest2770(prefix, "u1", "uploads/u1/files/f.txt")
	u2 := directManifest2770(prefix, "u2", "uploads/u1/files/f.txt", "uploads/u2/files/g.txt")
	for _, ms := range [][]*manifest.Manifest{{u2, u1}, {u1, u2}} {
		order := ms[0].UploadID + " first"
		objects := dataObjectKeys(ms, prefix)
		var copyObject *dataObject
		for i := range objects {
			if objects[i].key == copied {
				copyObject = &objects[i]
			}
		}
		require.NotNil(t, copyObject, "%s: the copy is among the objects", order)
		assert.ElementsMatch(t, []string{"u1", "u2"}, copyObject.by, order)
		for _, allow := range []bool{false, true} {
			f := &fakeTagging{tags: storedTags2770(file, copied, "x//y/uploads/u2/files/g.txt",
				"x//y/uploads/u1/manifest.json.gz", "x//y/uploads/u2/manifest.json.gz")}
			judged, outside := judgeTaggedOutside(context.Background(), f, "b", prefix, ms, nil, objects, allow)
			kept := taggingKept(judged)
			if allow {
				assert.Equal(t, []string{copied}, outside, order)
				assert.Empty(t, kept, "%s: nothing is kept", order)
				continue
			}
			assert.Empty(t, outside, order)
			require.Len(t, kept, 1, "%s: only the copy is kept", order)
			require.Contains(t, kept, copied, order)
			assert.True(t, kept[copied].AllowOutsideTags, "%s: %s", order, kept[copied].Reason)
			assert.Contains(t, kept[copied].Reason, "the root of upload u1 under the prefix", order)
		}
	}
}

// TestTagExistingError_FailsOnlyWhereTheFlagWouldTag pins the #2777 review,
// round 8: any kept object failed the run, so a genuine layout no flag tags,
// a copy in a root under the prefix cleaned that holds a manifest or a
// balance's prior key in a root that holds one, exited 1 every run, with
// nothing to clear it; and so did one the operator checked and tagged by
// hand, as the reason says to. Only a kept object --allow-outside-objects
// tags, not already tagged, fails the run now, as prune refuses only where
// the flag changes what it does. The rest are named, in the report and in
// the error when it fails, which quotes the first that fails it, and says
// a planted version may name them.
func TestTagExistingError_FailsOnlyWhereTheFlagWouldTag(t *testing.T) {
	never := keptObject{Key: "p/sub/uploads/n1/shard-0/chunk-0.tar.zst", NamedBy: []string{"u1"},
		Reason: "it is in s3://b/p/sub/uploads/n1/, the root of an upload in another dataset's uploads/ tree"}
	flagged := keptObject{Key: "p/notes/keep.txt", NamedBy: []string{"u1"}, Reason: "it is in no upload's root",
		AllowOutsideTags: true}
	tagged := flagged
	tagged.AlreadyTagged = true
	for _, tc := range []struct {
		name  string
		kept  []keptObject
		fails bool
	}{
		{name: "one no flag tags", kept: []keptObject{never}},
		{name: "one already tagged", kept: []keptObject{tagged}},
		{name: "both", kept: []keptObject{never, tagged}},
		{name: "one the flag tags", kept: []keptObject{never, tagged, flagged}, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &tagExistingReport{Bucket: "b", Prefix: "p", Objects: len(tc.kept), KeptObjects: tc.kept}
			var out strings.Builder
			require.NoError(t, printTagExistingReport(&out, r, false))
			for _, k := range tc.kept {
				assert.Contains(t, out.String(), "s3://b/"+k.Key, "the report names each")
			}
			assert.Contains(t, out.String(), "may have been planted by anyone who may write under the prefix")
			err := tagExistingError(r, nil)
			if !tc.fails {
				assert.NoError(t, err, "no flag changes what is done with them")
				return
			}
			require.Error(t, err)
			assert.ErrorContains(t, err, fmt.Sprintf("the first %q", "s3://b/p/notes/keep.txt"), "the one that fails it")
			assert.ErrorContains(t, err, "may have been planted by anyone who may write under the prefix")
			assert.ErrorContains(t, err, "No flag tags 1 of them")
			assert.ErrorContains(t, err, "1 of them already carry the tag")
		})
	}
}

// TestTagExisting_ARoleScopedToThePrefixAsTypedFailsOnlyForADirectFile
// pins the #2777 review, round 9, finding 1, and round 10, finding 2: under
// a role whose s3:ListBucket reaches x//y/* alone, judgeCleanedRoot's LIST
// of x/y/uploads/<id>/ is denied. Before v0.55.0 storedCopies said the
// denied listing of a resume's copy there, left it untagged and exited 0,
// for exactly that role, while tagDataObject failed the run for a direct
// file a release before v0.52.0 stored there, as its Holding was denied.
// Round 9 made both fail nothing. The copy is kept, named, and fails
// nothing, flag or not; the direct file is kept, named, and fails the run
// without the flag, as on main. With the flag each is tagged, as the
// operator vouches for what S3 denied.
func TestTagExisting_ARoleScopedToThePrefixAsTypedFailsOnlyForADirectFile(t *testing.T) {
	const prefix = "x//y"
	for _, tc := range []struct {
		name   string
		m      *manifest.Manifest
		object string // the object in the root under the prefix cleaned
		stored []string
		fails  bool // whether it fails the run without the flag
	}{
		{name: "a direct file stored before v0.52.0", m: directManifest2770(prefix, "u1", "x/y/uploads/u1/files/a.txt"),
			object: "x/y/uploads/u1/files/a.txt", stored: []string{"x/y/uploads/u1/files/a.txt"}, fails: true},
		{name: "a resume's copy", m: directManifest2770(prefix, "u1", "uploads/u1/files/a.txt"),
			object: "x/y/uploads/u1/files/a.txt",
			stored: []string{"x//y/uploads/u1/files/a.txt", "x/y/uploads/u1/files/a.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := []*manifest.Manifest{tc.m}
			require.True(t, slices.ContainsFunc(dataObjectKeys(ms, prefix), func(o dataObject) bool {
				return o.key == tc.object
			}), "the manifest names, or copies, %s", tc.object)
			for _, allow := range []bool{false, true} {
				f := &fakeTagging{tags: storedTags2770(append([]string{"x//y/uploads/u1/manifest.json.gz"}, tc.stored...)...)}
				api := scopedTagging{fakeTagging: f, list: prefix + "/"}
				objects, outside := judgeTaggedOutside(context.Background(), api, "b", prefix, ms, nil,
					dataObjectKeys(ms, prefix), allow)
				report := &tagExistingReport{Bucket: "b", Prefix: prefix, OutsideObjects: outside}
				tagExistingObjects(context.Background(), api, "b", objects, false, report)
				err := tagExistingError(report, nil)
				if allow {
					assert.Contains(t, f.puts, tc.object, "the flag tags it")
					assert.Empty(t, report.KeptObjects)
					assert.NoError(t, err)
					continue
				}
				assert.NotContains(t, f.puts, tc.object)
				require.Len(t, report.KeptObjects, 1, "it is named")
				k := report.KeptObjects[0]
				assert.Equal(t, tc.object, k.Key)
				assert.True(t, k.AllowOutsideTags, "%s", k.Reason)
				assert.Contains(t, k.Reason, "S3 denied listing")
				if !tc.fails {
					assert.NoError(t, err, "and fails nothing")
					assert.Contains(t, k.Reason, "fails nothing")
					continue
				}
				require.Error(t, err, "and fails the run, as on main")
				assert.Contains(t, err.Error(), tc.object)
				assert.NotContains(t, k.Reason, "fails nothing")
			}
		})
	}
}

// TestTagExisting_VouchesForADenialAnotherKeyOutranks pins the #2777
// review, round 10, finding 1: the flag vouched for what S3 denied
// (dataObject.vouched) only when a denial decided the object's verdict. A
// direct file a release before v0.52.0 stored in x/y/uploads/u1/ under the
// rooted prefix /x//y, whose LIST a role scoped to / is denied, is stored
// too at its rooted twin, /x/y/uploads/u1/, which holds no manifest. That
// key's verdict outranks the denial's, so with the flag tagDataObject's
// Holding of the file was denied, it failed, and the run exited 1. A
// denial at any key is vouched for now: with the flag it is tagged, and the
// run exits 0.
func TestTagExisting_VouchesForADenialAnotherKeyOutranks(t *testing.T) {
	const prefix, key, twin = "/x//y", "x/y/uploads/u1/files/a.txt", "/x/y/uploads/u1/files/a.txt"
	ms := []*manifest.Manifest{directManifest2770(prefix, "u1", key)}
	objects := dataObjectKeys(ms, prefix)
	require.Len(t, objects, 1)
	require.Equal(t, key, objects[0].key)
	require.True(t, objects[0].cleaned)
	require.Equal(t, []string{twin}, objects[0].alts, "its rooted twin")
	for _, allow := range []bool{false, true} {
		f := &fakeTagging{tags: storedTags2770("/x//y/uploads/u1/manifest.json.gz", key, twin)}
		api := scopedTagging{fakeTagging: f, list: "/"}
		judged, outside := judgeTaggedOutside(context.Background(), api, "b", prefix, ms, nil, dataObjectKeys(ms, prefix),
			allow)
		report := &tagExistingReport{Bucket: "b", Prefix: prefix, OutsideObjects: outside}
		tagExistingObjects(context.Background(), api, "b", judged, false, report)
		err := tagExistingError(report, nil)
		if !allow {
			require.Len(t, report.KeptObjects, 1)
			k := report.KeptObjects[0]
			assert.True(t, k.AllowOutsideTags, "%s", k.Reason)
			assert.NotContains(t, k.Reason, "S3 denied listing", "another key's verdict decides it")
			require.Error(t, err)
			continue
		}
		assert.Equal(t, []string{key}, f.puts, "the flag tags it where it was judged")
		assert.Zero(t, report.Failed, "%v", report.Failures)
		assert.NoError(t, err)
	}
}
