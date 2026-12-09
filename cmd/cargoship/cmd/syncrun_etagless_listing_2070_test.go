package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestGoneUploads_UnchainedVersionsOnAStoreWhoseListingsGiveNoETags pins
// #2070 at the chain check. The entry records the chain h → m → g → o, as
// in TestGoneUploads_UnchainedVersionsByRecords: a `dataset prune`
// compacted h, whose backup is the manifest a `cargoship balance --execute`
// stored, and removed g. The store's listings give no ETags, so h's
// manifest and backup are listed with "". A record made of such a listing
// holds "", which matched the compaction's "": the check saw no compaction,
// and named g and m. A "" is no ETag: the compaction is told from the
// manifest recorded by size, and a mark of it is held to the record by the
// ETag a HEAD gives, which the check makes of h's manifest only. With no
// HEAD, the mark can't be held to the record: the check names g and m, and
// says why.
func TestGoneUploads_UnchainedVersionsOnAStoreWhoseListingsGiveNoETags(t *testing.T) {
	const prefix = "p"
	up := manifest.UploadsPrefix(prefix)
	mkey := func(id string) string { return up + id + "/" + manifest.ManifestFileNameGZ }
	chunk := func(id string) string { return up + id + "/chunks/c-000.tar.zst" }
	objects := map[string]manifest.ObjectStamp{
		mkey("h"):                          {Key: mkey("h"), Size: 400},
		mkey("h") + preCompactBackupSuffix: {Key: mkey("h") + preCompactBackupSuffix, Size: 200},
	}
	for _, id := range []string{"h", "m", "o"} {
		objects[chunk(id)] = manifest.ObjectStamp{Key: chunk(id), Size: 1 << 20}
	}
	stamps := make(map[string]manifest.ObjectStamp)
	for _, id := range []string{"h", "m", "g", "o"} {
		stamps[id] = manifest.ObjectStamp{Key: mkey(id), Size: 100, ETag: `"` + id + `-v1"`}
	}
	rec := manifestcache.Recorded{Chain: []string{"h", "m", "g", "o"}, Stamps: stamps}
	cached := &manifest.Manifest{UploadID: "h", Prefix: prefix, Files: []manifest.FileEntry{
		{Path: "a.txt", S3Key: up + "h/files/a.txt"}, {Path: "b.txt", S3Key: up + "o/files/b.txt"}}}
	recordOf := func(etag string, size int64, compacted bool) map[string]manifestcache.Rewrite {
		return map[string]manifestcache.Rewrite{"h": {UploadID: "h", Manifests: map[string]string{mkey("h"): etag},
			ManifestSizes: map[string]int64{mkey("h"): size}, Compacted: compacted}}
	}
	compacted := map[string]string{mkey("h"): `"h-compacted"`}

	tests := []struct {
		name    string
		records map[string]manifestcache.Rewrite
		heads   map[string]string // what a HEAD gives; nil: denied
		want    []string          // the versions named gone from the chain
		cut     []string          // the chain for the entry to record
		untold  string            // why the mark couldn't be held to the record
	}{
		{"a record of the balance's manifest, with no ETag, and its size", recordOf("", 200, false), nil,
			nil, []string{"h"}, ""},
		{"a record of the balance's manifest, with no ETag, of the compaction's size", recordOf("", 400, false), nil,
			[]string{"g", "m"}, nil, ""},
		{"a mark, held to the record by a HEAD", recordOf(`"h-compacted"`, 400, true), compacted,
			nil, []string{"h"}, ""},
		{"a mark, a HEAD of another manifest", recordOf(`"h-compacted"`, 400, true),
			map[string]string{mkey("h"): `"h-put-back"`}, []string{"g", "m"}, nil, ""},
		{"a mark of another size, no HEAD", recordOf(`"h-compacted"`, 200, true), nil, []string{"g", "m"}, nil, ""},
		{"a mark, no HEAD", recordOf(`"h-compacted"`, 400, true), nil, []string{"g", "m"}, nil,
			"the store's listing gives no ETag of it, and a HEAD of it was denied ("},
		{"a mark with no ETag, as a build before #2070 records one", recordOf("", 400, true), compacted,
			[]string{"g", "m"}, nil, "this writer's record of it holds no ETag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests := 0
			gone, links, err := goneUploads(context.Background(), objectLister2012{objects: objects, requests: &requests,
				heads: tt.heads}, "b", prefix, cached, rec, tt.records)
			require.NoError(t, err)
			require.NoError(t, links.err)
			assert.Empty(t, gone, "the dataset reads files from h and o, which are stored")
			assert.Equal(t, tt.want, links.unchained)
			assert.Equal(t, tt.cut, links.cut)
			if tt.untold == "" {
				assert.Empty(t, links.untold)
				return
			}
			assert.Equal(t, "h", links.untold)
			assert.Equal(t, mkey("h"), links.untoldKey)
			assert.Contains(t, links.untoldWhy, tt.untold)
		})
	}

	t.Run("a store whose listings give ETags gets no HEAD", func(t *testing.T) {
		listed := make(map[string]manifest.ObjectStamp, len(objects))
		for k, st := range objects {
			st.ETag = `"x"`
			listed[k] = st
		}
		heads := 0
		lister := countingHeads2070{objectLister2012{objects: listed, requests: new(int), heads: compacted}, &heads}
		_, _, err := goneUploads(context.Background(), lister, "b", prefix, cached, rec, recordOf(`"x"`, 400, true))
		require.NoError(t, err)
		assert.Zero(t, heads)
	})
}

// countingHeads2070 is objectLister2012 counting its HEADs apart.
type countingHeads2070 struct {
	objectLister2012
	heads *int
}

func (l countingHeads2070) HeadObject(ctx context.Context, in *s3.HeadObjectInput,
	opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	*l.heads++
	return l.objectLister2012.HeadObject(ctx, in, opts...)
}

// TestExpiredListing_HeldToRecord pins how a version a record marks
// compacted is held to it (#2054 review, #2070): each final manifest listed
// is the one recorded, by the listing's ETag or a HEAD's; another, by ETag
// or, where either has none, by size, isn't; and one with no ETag of the
// size recorded can't be told from it.
func TestExpiredListing_HeldToRecord(t *testing.T) {
	const id = "20261208-0000000000002070"
	mf := "p/uploads/" + id + "/" + manifest.ManifestFileNameGZ
	enc := "p/uploads/" + id + "/" + manifest.EncryptedManifestFileNameGZ
	r := manifestcache.Rewrite{UploadID: id, Manifests: map[string]string{mf: `"m1"`},
		ManifestSizes: map[string]int64{mf: 100}}
	etagless := manifestcache.Rewrite{UploadID: id, Manifests: map[string]string{mf: ""},
		ManifestSizes: map[string]int64{mf: 100}}
	for _, tc := range []struct {
		name   string
		listed map[string]manifest.ObjectStamp
		heads  map[string]string
		r      manifestcache.Rewrite
		want   manifestMatch
	}{
		{"the one recorded", map[string]manifest.ObjectStamp{mf: {Key: mf, Size: 100, ETag: "m1"}}, nil, r, sameManifest},
		{"another", map[string]manifest.ObjectStamp{mf: {Key: mf, Size: 100, ETag: `"m2"`}}, nil, r, otherManifest},
		{"none listed", nil, nil, r, otherManifest},
		{"one at a key not recorded", map[string]manifest.ObjectStamp{mf: {Key: mf, Size: 100, ETag: `"m1"`},
			enc: {Key: enc, Size: 100, ETag: `"e"`}}, nil, r, otherManifest},
		{"no ETag listed, a HEAD's the one recorded", map[string]manifest.ObjectStamp{mf: {Key: mf, Size: 100}},
			map[string]string{mf: `"m1"`}, r, sameManifest},
		{"no ETag listed, a HEAD's another", map[string]manifest.ObjectStamp{mf: {Key: mf, Size: 100}},
			map[string]string{mf: `"m2"`}, r, otherManifest},
		{"no ETag listed, of another size", map[string]manifest.ObjectStamp{mf: {Key: mf, Size: 90}}, nil, r,
			otherManifest},
		{"no ETag listed, of the size recorded", map[string]manifest.ObjectStamp{mf: {Key: mf, Size: 100}}, nil, r,
			untoldManifest},
		{"no ETag recorded, a HEAD's listed", map[string]manifest.ObjectStamp{mf: {Key: mf, Size: 100}},
			map[string]string{mf: `"m1"`}, etagless, untoldManifest},
		{"no ETags, of the size recorded", map[string]manifest.ObjectStamp{mf: {Key: mf, Size: 100}}, nil, etagless,
			untoldManifest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &expiredListing{objects: tc.listed, heads: tc.heads, finals: map[string][]string{}}
			for k := range tc.listed {
				l.finals[id] = append(l.finals[id], k)
			}
			assert.Equal(t, tc.want, l.heldToRecord(id, tc.r))
		})
	}
}

// TestExpiredListing_CompactedRecordedWithNoETags pins compactedRecorded on
// a store whose listings give no ETags (#2070): a "" is no ETag, so the
// compaction is told from the manifest recorded by size, and a backup with
// no ETag isn't of the one a record with no sizes lists.
func TestExpiredListing_CompactedRecordedWithNoETags(t *testing.T) {
	const id = "20261208-0000000000002070"
	mf := "p/uploads/" + id + "/" + manifest.ManifestFileNameGZ
	bak := mf + preCompactBackupSuffix
	sized := manifestcache.Rewrite{UploadID: id, Manifests: map[string]string{mf: ""},
		ManifestSizes: map[string]int64{mf: 100}}
	stamp := func(k, etag string, size int64) manifest.ObjectStamp {
		return manifest.ObjectStamp{Key: k, ETag: etag, Size: size}
	}
	for _, tc := range []struct {
		name    string
		objects map[string]manifest.ObjectStamp
		r       manifestcache.Rewrite
		want    bool
	}{
		{"a compaction, its backup the size recorded",
			map[string]manifest.ObjectStamp{mf: stamp(mf, "", 300), bak: stamp(bak, "", 100)}, sized, true},
		{"the size recorded",
			map[string]manifest.ObjectStamp{mf: stamp(mf, "", 100), bak: stamp(bak, "", 100)}, sized, false},
		{"a record with no sizes, a backup with no ETag",
			map[string]manifest.ObjectStamp{mf: stamp(mf, `"m2"`, 300), bak: stamp(bak, "", 7)},
			manifestcache.Rewrite{UploadID: id, Manifests: map[string]string{mf: ""}}, false},
		{"a record with no sizes, none listed",
			map[string]manifest.ObjectStamp{mf: stamp(mf, "", 300), bak: stamp(bak, "", 7)},
			manifestcache.Rewrite{UploadID: id, Manifests: map[string]string{mf: `"m1"`}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &expiredListing{objects: tc.objects, finals: map[string][]string{id: {mf}}}
			assert.Equal(t, tc.want, l.compactedRecorded(id, tc.r))
		})
	}
}

// failingHead2070 is a store whose HEADs fail with err.
type failingHead2070 struct{ err error }

func (f failingHead2070) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return nil, f.err
}

// TestHeadManifest pins what a HEAD of a manifest a listing gave no ETag for
// reports (#2070): the HEAD, with its ETag, or why it gives none, a denial, a
// key gone, or none given, which leave it unknown; any other failure is
// returned.
func TestHeadManifest(t *testing.T) {
	const key = "p/uploads/u/manifest.json.gz"
	requests := 0
	heads := objectLister2012{objects: map[string]manifest.ObjectStamp{key: {Key: key, Size: 1}}, requests: &requests,
		heads: map[string]string{key: `"m"`}}
	head, why, err := headManifest(context.Background(), heads, "b", key, "u")
	require.NoError(t, err)
	require.NotNil(t, head)
	assert.Equal(t, `"m"`, aws.ToString(head.ETag))
	assert.Empty(t, why)

	heads.heads = map[string]string{key: ""}
	head, why, err = headManifest(context.Background(), heads, "b", key, "u")
	require.NoError(t, err)
	assert.Nil(t, head)
	assert.Equal(t, "a HEAD of it gave none either", why)

	heads.heads = map[string]string{}
	_, why, err = headManifest(context.Background(), heads, "b", key, "u")
	require.NoError(t, err)
	assert.Equal(t, "it was gone by a HEAD after the listing", why)

	heads.heads = nil
	_, why, err = headManifest(context.Background(), heads, "b", key, "u")
	require.NoError(t, err)
	assert.Contains(t, why, "a HEAD of it was denied (")

	boom := errors.New("connection reset")
	_, _, err = headManifest(context.Background(), failingHead2070{boom}, "b", key, "u")
	require.ErrorIs(t, err, boom)
	assert.Contains(t, err.Error(), "s3://b/"+key+", a manifest of upload u, which its listing gave none for")
}

// countingHeadClient2070 is a client whose HEADs answer with the ETag "h",
// counting them in heads, and whose other requests fail.
func countingHeadClient2070(heads *int) *s3.Client {
	answer := middleware.InitializeMiddlewareFunc("countingHeads2070", func(_ context.Context,
		in middleware.InitializeInput, _ middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if _, ok := in.Parameters.(*s3.HeadObjectInput); !ok {
			return middleware.InitializeOutput{}, middleware.Metadata{}, errors.New("not a HEAD")
		}
		*heads++
		return middleware.InitializeOutput{Result: &s3.HeadObjectOutput{ETag: aws.String(`"h"`)}}, middleware.Metadata{}, nil
	})
	return s3.New(s3.Options{Region: "us-west-2", Credentials: aws.AnonymousCredentials{},
		APIOptions: []func(*middleware.Stack) error{func(st *middleware.Stack) error {
			return st.Initialize.Add(answer, middleware.After)
		}}})
}

// TestSyncParent_HeadManifestsHeadsOnlyWhatTheListingGaveNoETag pins
// #2070's cost (#2073 review, L1): a snapshot's HEADs are of the final
// manifests its listing gave no ETag for, so a store whose listings give
// ETags gets none. They are made once.
func TestSyncParent_HeadManifestsHeadsOnlyWhatTheListingGaveNoETag(t *testing.T) {
	const prefix, id = "p", "u"
	mf := manifest.UploadsPrefix(prefix) + id + "/" + manifest.ManifestFileNameGZ
	chunk := manifest.UploadsPrefix(prefix) + id + "/chunk-0.tar.zst"
	for _, tc := range []struct {
		name    string
		objects map[string]string
		heads   int
		want    map[string]string // the ETags the HEADs gave, by key
	}{
		{"the listing gave the manifest's ETag", map[string]string{mf: `"m"`, chunk: `"c"`}, 0, nil},
		{"the listing gave none", map[string]string{mf: "", chunk: ""}, 1, map[string]string{mf: `"h"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			heads := 0
			p := &syncParent{client: countingHeadClient2070(&heads), bucket: "b", prefix: prefix, uploadID: id,
				objects: tc.objects}
			for range 2 {
				require.NoError(t, p.headManifests(context.Background()))
			}
			assert.Equal(t, tc.heads, heads, "the HEADs made")
			assert.Equal(t, tc.want, p.heads)
			assert.Empty(t, p.headless)
			assert.Equal(t, tc.objects[mf], p.objects[mf], "the listing's ETag is kept")
		})
	}
}
