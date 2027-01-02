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
	"github.com/aws/smithy-go"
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
// located is tagged at its key, where it was judged, and one it kept isn't
// tagged (#2770).
func TestTagDataObject_TagsWhereItWasJudged(t *testing.T) {
	f := &fakeTagging{tags: map[string]map[string]string{"p/uploads/u1/a": {}, "p/notes/x": {}}}
	l := locateDataObject(context.Background(), f, "b", dataObject{key: "p/uploads/u1/a"})
	require.NoError(t, l.err)
	_, err := tagDataObject(context.Background(), f, "b", dataObject{key: "p/uploads/u1/a", located: &l}, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"p/uploads/u1/a"}, f.puts, "tagged where it was judged")

	// Gone from where it was judged: not tagged.
	f.puts = nil
	delete(f.tags, "p/uploads/u1/a")
	_, err = tagDataObject(context.Background(), f, "b", dataObject{key: "p/uploads/u1/a", located: &l}, false)
	require.ErrorContains(t, err, "where it was judged")
	assert.Empty(t, f.puts, "not tagged")

	f.puts = nil
	_, err = tagDataObject(context.Background(), f, "b", dataObject{key: "p/notes/x", kept: &keptObject{Reason: "kept"}}, false)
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

	_, err := tagDataObject(context.Background(), f, "b", o, false)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"team": "genomics", "retain": "legal", lifecycle.ChunkTagKey: lifecycle.ChunkTagValue},
		f.tags["p/notes/x"], "the tag added between the passes is kept")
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
// it is kept, flag or not, whatever that dataset's other roots hold: what is
// stored there can't be told apart from another upload's, so it is left
// untransitioned, for the operator to tag by hand once checked.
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
				assert.Equal(t, tc.key, judged[0].kept.Key)
				assert.True(t, strings.HasPrefix(judged[0].kept.Reason, "it is in s3://b/"+root+", the root of an "+
					"upload in another dataset's uploads/ tree"), "allow %v: %s", allow, judged[0].kept.Reason)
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
// prefix as typed. In the root of a sibling dataset it was taken for one in
// no upload's root and tagged. Round 3: in an upload's root of any tree but
// the prefix's own (manifest.UploadRootsOf), it is kept, flag or not, with
// no LIST, whatever that tree's other roots hold.
func TestJudgeTaggedOutside_JudgesEverySpellingOfAnUploadsRoot(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		// key is the object's key the manifest of u1 names, where it is
		// stored.
		key    string
		stored []string
		// root is the upload root it is kept in.
		root string
	}{
		{name: "a nested dataset's root", prefix: "p", key: "p/sub/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"p/sub/uploads/u5/manifest.json.gz"}, root: "p/sub/uploads/x/"},
		{name: "a sibling dataset's root", prefix: "p", key: "q/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"q/uploads/u5/manifest.partial.json.gz"}, root: "q/uploads/x/"},
		{name: "a root of a tree that holds no manifest", prefix: "p", key: "q/uploads/x/shard-0/chunk-0.tar.zst",
			stored: []string{"q/uploads/u5/notes.txt"}, root: "q/uploads/x/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := dataObject{key: tc.key, by: []string{"u1"}}
			ms := []*manifest.Manifest{chunkedManifest2770(tc.prefix, "u1", "uploads/u1/shard-0/chunk-0.tar.zst")}
			for _, allow := range []bool{true, false} {
				f := &fakeTagging{tags: storedTags2770(append([]string{tc.key}, tc.stored...)...)}
				judged, outside := judgeTaggedOutside(context.Background(), f, "b", tc.prefix, ms, nil, []dataObject{o}, allow)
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

// scopedTagging is a fakeTagging behind a role whose s3:ListBucket reaches
// prefixes under list alone, when it is set.
type scopedTagging struct {
	*fakeTagging
	list string
}

func (s scopedTagging) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if s.list != "" && !strings.HasPrefix(aws.ToString(in.Prefix), s.list) {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	}
	return s.fakeTagging.ListObjectsV2(ctx, in, opts...)
}

// TestJudgeTaggedOutside_ListsEverySpellingOfARoot pins the #2777 review,
// round 7, finding 2: holding returned at the first root whose LIST failed,
// as manifest.StoredUploads.Holding does, so S3 denying the LIST of one
// spelling's root read as a denial, which --allow-outside-objects tags,
// before the root of another spelling, which may hold another upload's
// manifest, was listed. Under a role whose s3:ListBucket reaches /p/* alone,
// S3 denies the LIST of p/uploads/u1/, the root as the prefix's own spells
// it, and a return there left /p/uploads/u1/ unlisted, a spelling with a
// leading "/" that no release since v0.58.0 writes but a bucket may hold
// (#3167). So a chunk in u1's root, which a version planted at u9 names,
// read as in a root S3 denied listing, and the flag tagged it, though
// /p/uploads/u1/ holds a manifest. Every spelling is listed: one that holds
// a manifest keeps it, flag or not, and a denial is reported only when none
// does.
func TestJudgeTaggedOutside_ListsEverySpellingOfARoot(t *testing.T) {
	const chunk = "p/uploads/u1/shard-0/chunk-0.tar.zst"
	ms := []*manifest.Manifest{chunkedManifest2770("p", "u9", "uploads/u1/shard-0/chunk-0.tar.zst")}
	objects := dataObjectKeys(ms, "p")
	require.Len(t, objects, 1)
	require.Equal(t, chunk, objects[0].key)
	for _, held := range []bool{true, false} {
		for _, allow := range []bool{false, true} {
			stored := []string{chunk, "p/uploads/u9/manifest.json.gz"}
			if held {
				stored = append(stored, "/p/uploads/u1/manifest.json.gz")
			}
			f := scopedTagging{fakeTagging: &fakeTagging{tags: storedTags2770(stored...)}, list: "/p/"}
			judged, outside := judgeTaggedOutside(context.Background(), f, "b", "p", ms, nil, objects, allow)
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
			require.NotNil(t, judged[0].kept, "allow %v: /p/uploads/u1/ holds a manifest", allow)
			assert.False(t, judged[0].kept.AllowOutsideTags, "allow %v: %s", allow, judged[0].kept.Reason)
			assert.Equal(t, "the object there may be another upload's (one is stored at /p/uploads/u1/)",
				judged[0].kept.Reason, "allow %v", allow)
		}
	}
}

// TestJudgeTaggedOutside_TagsWhereS3DeniesARootsListingOnlyWithTheFlag pins
// the #2777 review, round 6, finding 2: a role whose s3:ListBucket is
// scoped elsewhere is denied the LIST of a root under the prefix, so whether a
// manifest is stored there couldn't be told, and the object was kept
// whatever the flags, though the help says the flag tags what S3 denies
// CargoShip. It is kept without the flag, naming it, and tagged with it.
func TestJudgeTaggedOutside_TagsWhereS3DeniesARootsListingOnlyWithTheFlag(t *testing.T) {
	for _, tc := range []struct {
		name, list, stored string
		ms                 []*manifest.Manifest
	}{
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

// TestTagExistingError_FailsOnlyWhereTheFlagWouldTag pins the #2777 review,
// round 8: any kept object failed the run, so one no flag tags exited 1
// every run, with nothing to clear it; and so did one the operator checked
// and tagged by hand, as the reason says to. Only a kept object --allow-outside-objects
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
