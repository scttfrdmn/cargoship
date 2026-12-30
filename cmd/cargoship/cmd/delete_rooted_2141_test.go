package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestRootedListingTrigger pins when delete's guard lists /p/uploads/ for
// the versions a release before v0.44.0 stored there (#2141), and what it
// says why: when the upload deleted, or a version under p, records "/p"; when
// the upload, or a version under p that depends on it, may have been written
// by such a release (the #2472 review); and never at a bucket root.
func TestRootedListingTrigger(t *testing.T) {
	current := &manifest.Manifest{UploadID: "cur", Version: manifest.ManifestVersion, Prefix: "p"}
	old := &manifest.Manifest{UploadID: "old", Version: "2.2", Prefix: "p"}
	onTarget := &manifest.Manifest{UploadID: "dep", Version: "2.2", Prefix: "p", PreviousManifestID: "u"}
	onDep := &manifest.Manifest{UploadID: "dep2", Version: "2.2", Prefix: "p", PreviousManifestID: "dep"}
	newOnTarget := &manifest.Manifest{UploadID: "dep", Version: manifest.ManifestVersion, Prefix: "p", PreviousManifestID: "u"}
	// #2472 r2, nit 3: a compacted version builds on nothing, and names the
	// target's objects by key (manifest.ReferencingUploads, #1022).
	const ownKey = "p/uploads/u/files/base"
	compacted := &manifest.Manifest{UploadID: "cmp", Version: "2.2", Prefix: "p", Files: []manifest.FileEntry{
		{Path: "base", S3Key: ownKey}, {Path: "a", S3Key: "p/uploads/cmp/files/a"}}}
	unrelated := &manifest.Manifest{UploadID: "cmp", Version: "2.2", Prefix: "p", Files: []manifest.FileEntry{
		{Path: "a", S3Key: "p/uploads/cmp/files/a"}}}
	newCompacted := &manifest.Manifest{UploadID: "cmp", Version: manifest.ManifestVersion, Prefix: "p",
		Files: compacted.Files}
	for _, tc := range []struct {
		name   string
		prefix string
		target *manifest.Manifest
		keys   []string
		all    []*manifest.Manifest
		want   string
	}{
		{name: "a dataset this build wrote", prefix: "p", target: current, all: []*manifest.Manifest{current}},
		{name: "no final manifest, nothing else", prefix: "p"},
		{name: "the upload records /p", prefix: "p", target: &manifest.Manifest{Version: manifest.ManifestVersion, Prefix: "/p"},
			want: `upload u records the prefix "/p"`},
		{name: "the upload is format 2.2", prefix: "p", target: &manifest.Manifest{Version: "2.2", Prefix: "p"},
			want: "upload u records manifest format 2.2, which every release before v0.51.0 wrote"},
		{name: "the upload records no format", prefix: "p", target: &manifest.Manifest{Prefix: "p"},
			want: "upload u records no manifest format"},
		{name: "a version under p records /p", prefix: "p", target: current,
			all:  []*manifest.Manifest{current, {UploadID: "r", Version: manifest.ManifestVersion, Prefix: "/p"}},
			want: `upload r records the prefix "/p"`},
		{name: "a version under p that builds on it is format 2.2", prefix: "p", target: current,
			all: []*manifest.Manifest{onTarget}, want: "upload dep records manifest format 2.2"},
		{name: "one that builds on one that builds on it", prefix: "p", target: current,
			all: []*manifest.Manifest{newOnTarget, onDep}, want: "upload dep2 records manifest format 2.2"},
		{name: "an older version under p it doesn't build on", prefix: "p", target: current,
			all: []*manifest.Manifest{old, current}},
		{name: "a version under p that names its objects is format 2.2", prefix: "p", target: current,
			keys: []string{ownKey}, all: []*manifest.Manifest{current, compacted},
			want: "upload cmp records manifest format 2.2"},
		{name: "a version under p that names none of its objects is format 2.2", prefix: "p", target: current,
			keys: []string{ownKey}, all: []*manifest.Manifest{current, unrelated}},
		{name: "a version under p that names its objects is this build's", prefix: "p", target: current,
			keys: []string{ownKey}, all: []*manifest.Manifest{current, newCompacted}},
		{name: "no final manifest, an older version under p", prefix: "p", all: []*manifest.Manifest{old}},
		{name: "at a bucket root", prefix: "", target: &manifest.Manifest{Version: "2.2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := rootedListingTrigger(tc.prefix, "u", tc.target, tc.keys, tc.all)
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tc.want)
		})
	}
}

// TestOlderVersionClause pins what decides a failed listing of an orphan's
// rooted root (rootedOrphanProbe.judge, the #2472 review, I1): any version
// under the prefix that records "/p" or may have been written by a release
// before v0.44.0.
func TestOlderVersionClause(t *testing.T) {
	assert.Empty(t, olderVersionClause(nil))
	assert.Empty(t, olderVersionClause([]*manifest.Manifest{{UploadID: "a", Version: manifest.ManifestVersion, Prefix: "p"}}))
	assert.Contains(t, olderVersionClause([]*manifest.Manifest{{UploadID: "a", Version: "2.2", Prefix: "p"}}),
		"upload a records manifest format 2.2")
	assert.Contains(t, olderVersionClause([]*manifest.Manifest{{UploadID: "a", Version: "2.2", Prefix: "p"},
		{UploadID: "b", Version: manifest.ManifestVersion, Prefix: "/p"}}), `upload b records the prefix "/p"`)
}

// TestRootedOrphanProbe pins the probe of an orphan's rooted roots (#2472
// review, I1): from the prefix however it is spelled, an object there
// refuses, and a failed listing refuses under a dataset an older release
// wrote, and on any failure but S3's refusal, and warns otherwise. #2988
// review, round 4: and for an upload whose ID a release before v0.51.0 may
// have made; otherwise nothing of the upload is there, and it notes so.
func TestRootedOrphanProbe(t *testing.T) {
	ctx := context.Background()
	assert.Nil(t, rootedOrphanRoots("", "u"))
	for _, p := range []string{"p", "/p", "p/"} {
		assert.Equal(t, []string{"/p/uploads/u/", "/p//uploads/u/"}, rootedOrphanRoots(p, "u"), p)
	}
	assert.Equal(t, []string{"/x//y/uploads/u/", "/x/y/uploads/u/", "/x//y//uploads/u/"}, rootedOrphanRoots("x//y", "u"))

	probe, err := probeRootedOrphan(ctx, &fakeLister{}, "b", "p", "u", nil, nil)
	require.NoError(t, err)
	assert.Nil(t, probe, "nothing there")
	_, err = probeRootedOrphan(ctx, &fakeLister{pageSize: 1, objects: map[string]int64{"/p/uploads/u/" +
		manifest.PartialManifestFileNameGZ: 1}}, "b", "p", "u", nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to delete upload u: it has no manifest, and objects of it are under "+
		"s3://b//p/uploads/u/")
	assert.Contains(t, err.Error(), pipeline.StrayPrefixRemovalGuide)

	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	probe, err = probeRootedOrphan(ctx, &fakeLister{err: denied}, "b", "p", "u", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, probe)
	var w bytes.Buffer
	// #2988 review, round 4: the upload's ID judges too. "u" may be one a
	// release before v0.51.0 made, and only such a release stored anything
	// of an upload there; one a release since made has nothing there.
	err = probe.judge(&w, "b", "p", "u", []*manifest.Manifest{{UploadID: "a", Version: manifest.ManifestVersion}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "such a release may have stored some, as its ID, u, may be one a release before "+
		"v0.51.0 made (each since makes one that ends in 16 hex digits)")
	const modern = "20261229-0123456789abcdef"
	require.NoError(t, probe.judge(&w, "b", "p", modern, []*manifest.Manifest{{UploadID: "a", Version: manifest.ManifestVersion}}))
	assert.Contains(t, w.String(), "Rooted roots:     s3://b//p/uploads/u/, where a release before v0.52.0 stored an "+
		"upload to s3://b//p, isn't listed: S3 refused it (")
	assert.Contains(t, w.String(), "nor does a manifest under s3://b/p record the prefix \"/p\"")
	assert.NotContains(t, w.String(), "⚠️", "nothing of the upload is there: a note, no warning")
	// #2472 r2, nit 1: the versions it means are under p/, however p is spelled.
	for _, p := range []string{"/p", "p/"} {
		w.Reset()
		require.NoError(t, probe.judge(&w, "b", p, modern, []*manifest.Manifest{{UploadID: "a", Version: manifest.ManifestVersion}}))
		assert.Contains(t, w.String(), "nor does a manifest under s3://b/p record the prefix \"/p\"", p)
		assert.Contains(t, w.String(), "stored an upload to s3://b//p, isn't listed", p)
	}
	err = probe.judge(&w, "b", "p", "u", []*manifest.Manifest{{UploadID: "a", Version: "2.2"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upload a records manifest format 2.2")
	assert.Contains(t, err.Error(), "Allow s3:ListBucket on the prefix /p/uploads/u/")
	err = (&rootedOrphanProbe{objects: []*rootedListing{{root: "/p/uploads/u/", err: errors.New("SlowDown")}}}).judge(&w, "b",
		"p", modern, nil)
	require.ErrorContains(t, err, "Fix the listing")
	assert.NoError(t, (*rootedOrphanProbe)(nil).judge(&w, "b", "p", "u", nil))

	// #2484: a failed listing of the multipart uploads there is judged so
	// too, with no object there or with its listing refused as well.
	open := []*rootedListing{{root: "/p/uploads/u/", err: denied}}
	probe, err = probeRootedOrphan(ctx, &fakeLister{}, "b", "p", "u", open, nil)
	require.NoError(t, err)
	require.NotNil(t, probe, "the multipart uploads there couldn't be listed")
	w.Reset()
	require.NoError(t, probe.judge(&w, "b", "p", modern, []*manifest.Manifest{{UploadID: "a", Version: manifest.ManifestVersion}}))
	assert.Contains(t, w.String(), "the multipart uploads open under s3://b//p/uploads/u/, where a release before v0.52.0 "+
		"stored an upload to s3://b//p, aren't listed: S3 refused it")
	assert.Contains(t, w.String(), "None of upload "+modern+" is open there")
	assert.NotContains(t, w.String(), "isn't listed: S3", "the objects there were listed")
	err = probe.judge(&w, "b", "p", "u", []*manifest.Manifest{{UploadID: "a", Version: "2.2"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "whether multipart uploads of it are open under s3://b//p/uploads/u/ too")
	assert.Contains(t, err.Error(), "such a release may have left one open, as upload a records manifest format 2.2")
	assert.Contains(t, err.Error(), "Allow s3:ListBucketMultipartUploads on the bucket b")
	err = (&rootedOrphanProbe{open: []*rootedListing{{root: "/p/uploads/u/", err: errors.New("SlowDown")}}}).judge(&w, "b",
		"p", modern, nil)
	require.ErrorContains(t, err, "Fix the listing")
	probe, err = probeRootedOrphan(ctx, &fakeLister{err: denied}, "b", "p", "u", open, nil)
	require.NoError(t, err)
	w.Reset()
	require.NoError(t, probe.judge(&w, "b", "p", modern, nil))
	assert.Contains(t, w.String(), "Rooted roots:     s3://b//p/uploads/u/, where a release before v0.52.0 stored an "+
		"upload to s3://b//p, isn't listed: S3 refused it")
	assert.Contains(t, w.String(), "the multipart uploads open under s3://b//p/uploads/u/, where a release before v0.52.0 "+
		"stored an upload to s3://b//p, aren't listed: S3 refused it")
	require.Error(t, probe.judge(&w, "b", "p", "u", nil), "u may be an ID a release before v0.51.0 made")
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
	at, err := finalManifestRoot(context.Background(), f, "b", []string{own}, nil)
	require.NoError(t, err)
	assert.Empty(t, at, "no final manifest directly under %s", own)
	at, err = finalManifestRoot(context.Background(), f, "b", []string{own, rooted}, nil)
	require.NoError(t, err)
	assert.Equal(t, rooted, at)
	// #2472 review, I2: nor is a file the upload names.
	at, err = finalManifestRoot(context.Background(), f, "b", []string{own, rooted},
		map[string]bool{rooted + manifest.EncryptedManifestFileNameGZ: true})
	require.NoError(t, err)
	assert.Empty(t, at, "a file of the upload at a manifest's key is no manifest")

	f.err = errors.New("AccessDenied")
	_, err = finalManifestRoot(context.Background(), f, "b", []string{own}, nil)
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
		"/p//uploads/e/" + manifest.ManifestFileNameGZ:       1,
	}}
	final, interrupted, err := listRootedUploadIDs(context.Background(), f, "bucket", "/p/uploads/")
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, final)
	assert.Equal(t, []string{"b"}, interrupted)
	assert.Equal(t, []string{"/p/uploads/", "/p/uploads/", "/p/uploads/"}, f.prefixes, "it lists /p/uploads/ only, page by page")
	f.prefixes = nil
	final, interrupted, err = listRootedUploadIDs(context.Background(), f, "bucket", "/p//uploads/")
	require.NoError(t, err)
	assert.Equal(t, []string{"e"}, final, "and /p//uploads/, where a sync before v0.44.0 stored one to s3://b//p/ (#2545)")
	assert.Empty(t, interrupted)
	assert.Equal(t, []string{"/p//uploads/"}, f.prefixes)

	f.err = errors.New("AccessDenied")
	_, _, err = listRootedUploadIDs(context.Background(), f, "bucket", "/p/uploads/")
	require.Error(t, err)
	msg := rootedListingError("bucket", "/p/uploads/", "u", "upload u records manifest format 2.2", err).Error()
	assert.Contains(t, msg, "refusing to delete upload u: a version stored under s3://bucket//p/uploads/, where a release "+
		"before v0.44.0 stored an upload to s3://bucket//p, may build on it, as upload u records manifest format 2.2")
	assert.Contains(t, msg, "Allow s3:ListBucket on the prefix /p/uploads/")
	assert.Contains(t, msg, "Nothing was deleted")
}

// TestPlanRootedDelete pins what a delete adds for an upload held rooted
// (#2141): nothing for one that isn't, its rooted roots and manifest keys
// for one that is, and a refusal when path.Join cleans its prefix to the
// bucket root.
func TestPlanRootedDelete(t *testing.T) {
	ctx := context.Background()
	plan, err := planRootedDelete(ctx, &fakeLister{}, &manifest.Manifest{UploadID: "u", Prefix: "p"}, "b", "p", "u")
	require.NoError(t, err)
	assert.Nil(t, plan, "an upload that records p")

	plan, err = planRootedDelete(ctx, &fakeLister{}, &manifest.Manifest{UploadID: "u", Prefix: "/p"}, "b", "p", "u")
	require.NoError(t, err)
	assert.Nil(t, plan, "one that records /p with nothing under /p/uploads/u/ was moved")

	f := &fakeLister{pageSize: 10, objects: map[string]int64{"/x/y/uploads/u/files/a.txt": 1}}
	plan, err = planRootedDelete(ctx, f, &manifest.Manifest{UploadID: "u", Prefix: "/x//y"}, "b", "x//y", "u")
	require.NoError(t, err)
	require.NotNil(t, plan)
	assert.Equal(t, []string{"/x//y/uploads/u/", "/x/y/uploads/u/"}, plan.listed())
	assert.Equal(t, []string{"x//y/uploads/u/", "x//y//uploads/u/", "/x//y/uploads/u/"}, plan.sweepRoots("x//y", "u"),
		"the objects its manifest doesn't name go from its own roots, and /x//y/uploads/u/")
	assert.Contains(t, plan.manifestKeys(), "/x//y/uploads/u/"+manifest.ManifestFileNameGZ)

	f = &fakeLister{pageSize: 10, objects: map[string]int64{"/uploads/u/files/a.txt": 1}}
	_, err = planRootedDelete(ctx, f, &manifest.Manifest{UploadID: "u", Prefix: "/x/.."}, "b", "x/..", "u")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "A delete can't name its files there: s3://b//uploads/u/ is also where an upload to "+
		"the bucket root was stored")
	assert.Contains(t, err.Error(), "Nothing was deleted")
	// The same, as v0.43.1 stored it, with its manifest under /x/../uploads/u/.
	f.objects["/x/../uploads/u/"+manifest.ManifestFileNameGZ] = 1
	_, err = planRootedDelete(ctx, f, &manifest.Manifest{UploadID: "u", Prefix: "/x/.."}, "b", "x/..", "u")
	require.ErrorContains(t, err, "A delete can't name its files there")
	// Once its files are removed, as the guide says, it is deleted.
	delete(f.objects, "/uploads/u/files/a.txt")
	plan, err = planRootedDelete(ctx, f, &manifest.Manifest{UploadID: "u", Prefix: "/x/.."}, "b", "x/..", "u")
	require.NoError(t, err)
	require.NotNil(t, plan)
	assert.Equal(t, "/x/../uploads/u/", plan.own)

	// #2514: a manifest that records "/p" and another upload ID than the
	// one deleted names that upload's rooted roots.
	f = &fakeLister{pageSize: 10, objects: map[string]int64{"/p/uploads/a/shard-0/chunk-0.tar.zst": 1}}
	_, err = planRootedDelete(ctx, f, &manifest.Manifest{UploadID: "a", Prefix: "/p"}, "b", "p", "u")
	require.ErrorContains(t, err, `refusing to delete upload u: its manifest records upload ID "a" and the prefix "/p"`)
	plan, err = planRootedDelete(ctx, f, &manifest.Manifest{UploadID: "a", Prefix: "p"}, "b", "p", "u")
	require.NoError(t, err)
	assert.Nil(t, plan, "one that records p has no rooted root to name")
	// #2511 review 2, N-a: nor has one read under another prefix.
	plan, err = planRootedDelete(ctx, f, &manifest.Manifest{UploadID: "a", Prefix: "/p"}, "b", "q", "u")
	require.NoError(t, err)
	assert.Nil(t, plan, "one read under another prefix has no rooted root to name")

	var nilPlan *rootedDelete
	assert.Nil(t, nilPlan.listed())
	assert.Nil(t, nilPlan.manifestKeys())
	assert.Equal(t, uploadRoots("p", "u"), nilPlan.sweepRoots("p", "u"))
}

// TestRootedMultipartRoots pins I1 and N3 of the #2511 review (#2514): the
// rooted roots delete lists the multipart uploads of a manifest that records
// "/p" under are built from the upload ID deleted, not the one a copy's
// partial manifest keeps, and are /p/uploads/<id>/ only, not the root of
// the prefix path.Join cleaned, another dataset's uploads/ tree.
//
// #2511 review 2, N-d: the cleaned root is returned as skipped, which the
// delete says it didn't list.
func TestRootedMultipartRoots(t *testing.T) {
	for _, tc := range []struct {
		name          string
		m             *manifest.Manifest
		prefix, id    string
		want, skipped []string
	}{
		{"its rooted root", &manifest.Manifest{UploadID: "u", Prefix: "/x"}, "x", "u", []string{"/x/uploads/u/"}, nil},
		{"the deleted ID's, not the one a copy records", &manifest.Manifest{UploadID: "a", Prefix: "/x"}, "x", "u",
			[]string{"/x/uploads/u/"}, nil},
		{"not the cleaned root", &manifest.Manifest{UploadID: "u", Prefix: "/x//y"}, "x//y", "u",
			[]string{"/x//y/uploads/u/"}, []string{"/x/y/uploads/u/"}},
		{"the slash root of one that records /x/ (#2545)", &manifest.Manifest{UploadID: "u", Prefix: "/x/"}, "x", "u",
			[]string{"/x//uploads/u/"}, []string{"/x/uploads/u/"}},
		{"none for a copy under another prefix", &manifest.Manifest{UploadID: "u", Prefix: "/x"}, "y", "u", nil, nil},
		{"none for one that records p", &manifest.Manifest{UploadID: "u", Prefix: "x"}, "x", "u", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listed, skipped := rootedMultipartRoots(nil, tc.m, tc.prefix, tc.id)
			assert.Equal(t, tc.want, listed)
			assert.Equal(t, tc.skipped, skipped)
		})
	}
	listed, skipped := orphanMultipartRoots("x//y", "u")
	assert.Equal(t, []string{"/x//y/uploads/u/", "/x//y//uploads/u/"}, listed, "an upload with no manifest's too, "+
		"under both of its own roots (#2545)")
	assert.Equal(t, []string{"/x/y/uploads/u/"}, skipped)
	listed, skipped = orphanMultipartRoots("", "u")
	assert.Empty(t, listed, "none at a bucket root")
	assert.Empty(t, skipped)
	held := &rootedDelete{roots: []string{"/x//y/uploads/u/", "/x/y/uploads/u/"}}
	listed, skipped = rootedMultipartRoots(held, &manifest.Manifest{UploadID: "u", Prefix: "/x//y"}, "x//y", "u")
	assert.Equal(t, held.roots, listed, "one held rooted lists its roots as #2472 planned them")
	assert.Nil(t, skipped)
}

// TestNamesOthersRootedRoots pins #2514 and N-a of the #2511 review, round
// 2: delete refuses a copy whose partial manifest records another upload ID
// and the prefix it is read under with a leading slash, and only that one.
func TestNamesOthersRootedRoots(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		recorded, recordedPrefix string
		prefix                   string
		want                     bool
	}{
		{"a copy that records /p, read under p", "a", "/p", "p", true},
		{"the same, the prefix nested", "a", "/p/q", "p/q", true},
		// #2511 review 3, T1: HeldRootedAt and the rooted roots fold the
		// read prefix with NormalizePrefix, so the refusal must too: a raw
		// compare let `--prefix x/` delete the original's data.
		{"the same, read under p/", "a", "/p", "p/", true},
		{"the same, read under /p", "a", "/p", "/p", true},
		{"the same, read under //p//", "a", "/p", "//p//", true},
		{"the upload itself", "u", "/p", "p", false},
		{"a copy that records p", "a", "p", "p", false},
		{"a copy that records /p, read under another prefix", "a", "/p", "q", false},
		{"a copy that records /p, read at the bucket root", "a", "/p", "", false},
		{"a copy that records the bucket root", "a", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, namesOthersRootedRoots(tc.recorded, tc.recordedPrefix, tc.prefix, "u"))
		})
	}
}

// TestUnreadablePartialsRefusal_NamesARemovalThatWorks pins S2 of the #2511
// review, round 2: prune's refusal named `cargoship delete <copy>
// --allow-relocated` for every partial copy, which delete refuses for one
// whose partial manifest records "/p" (#2514). For that one it names the
// removal by hand. #2577: and says a release before v0.52.0 stored the
// original's objects there, not one before v0.44.0.
func TestUnreadablePartialsRefusal_NamesARemovalThatWorks(t *testing.T) {
	mismatch := func(id string) error { return &manifest.UploadIDMismatchError{Requested: id, Recorded: "a"} }
	err := unreadablePartialsRefusal("b", "p", []unreadableManifest{
		{UploadID: "c1", Err: mismatch("c1"), Prefix: "/p"},
		{UploadID: "c2", Err: mismatch("c2"), Prefix: "p"},
		{UploadID: "c3", Err: mismatch("c3"), Prefix: "/q"},
	})
	require.Error(t, err)
	msg := err.Error()
	t.Log(msg)
	first, rest, ok := strings.Cut(msg, "\n  - c2:")
	require.True(t, ok, msg)
	assert.Contains(t, first, `c1: its partial manifest records upload a and the prefix "/p", so it is a copy of upload a, `+
		"and its keys name that upload's objects, which may be under s3://b//p/uploads/a/, where a release before "+
		"v0.52.0 stored them: `cargoship delete` refuses it (#2514). Remove the copy first, by hand: delete the "+
		"objects under s3://b/p/uploads/c1/. Until they are gone, prune under this prefix is refused, and so is the "+
		"delete of upload a there, as the copy's partial manifest is one neither can read. Then, to remove upload a "+
		"too, delete it by its own URL.")
	assert.NotContains(t, first, "--allow-relocated", "delete refuses that one")
	assert.Contains(t, rest, "`cargoship delete s3://b/p/uploads/c2 --allow-relocated` removes only the objects under "+
		"its own uploads/c2/.")
	assert.Contains(t, rest, "`cargoship delete s3://b/p/uploads/c3 --allow-relocated` removes only the objects under "+
		"its own uploads/c3/.", "one that records another prefix is deleted")
}

// TestRootedRootsNotes_AreWrittenTerminalSafe pins the #2988 review, round 5,
// nit: the Rooted roots: notes wrote the bucket, the prefix and S3's error,
// which may quote a key, as they were, so a prefix with an escape sequence in
// it, as a user may type one, reached the terminal as one. Each note is
// written as cleanedLeft.printBy writes its lines (terminalSafe).
func TestRootedRootsNotes_AreWrittenTerminalSafe(t *testing.T) {
	ctx := context.Background()
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied \x1b[2J"}
	const prefix, id = "p\x1b]0;owned\a", "20261229-0123456789abcdef"
	var w bytes.Buffer
	probe, err := probeRootedOrphan(ctx, &fakeLister{err: denied}, "b", prefix, id, nil, nil)
	require.NoError(t, err)
	require.NoError(t, probe.judge(&w, "b", prefix, id, nil))
	probe.notLookedAt(&w, "b")
	rr := &manifest.RootedReadRefusedError{NotFound: errors.New("not found"), Bucket: "b", Prefix: prefix, UploadID: id,
		Err: denied}
	unseen, err := probeUnseenRootedManifest(ctx, &fakeLister{err: denied}, "b", prefix, id, rr)
	require.NoError(t, err)
	require.NoError(t, unseen.judge(&w, "b", prefix, id, ""))
	out := w.String()
	assert.GreaterOrEqual(t, strings.Count(out, "Rooted roots:"), 3, "the notes, beside the result, and the unseen's:\n%s", out)
	assert.Equal(t, strings.Count(out, "Rooted roots:"), strings.Count(out, "\n"), "a line each:\n%s", out)
	assert.NotContains(t, out, "\x1b", "an escape sequence reached the terminal")
	assert.NotContains(t, out, "\a")
}

// TestRootedReadRefusals_SayADryRunFirst pins #2994. Each refusal whose way
// on is a role that may read under an upload's rooted root said to run
// delete again with it, and no more. With that read, delete reads a final
// manifest of the upload there, when one is there, and plans the delete of
// the completed upload, which nothing then refuses: run again with --yes, as
// a script retries, it deleted that upload. Each says to run it as a dry run
// first, and which of the plan's lines says the upload is complete.
func TestRootedReadRefusals_SayADryRunFirst(t *testing.T) {
	ctx := context.Background()
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	rr := &manifest.RootedReadRefusedError{NotFound: errors.New("not found"), Bucket: "b", Prefix: "p", UploadID: "u",
		Err: denied}
	unseen, err := probeUnseenRootedManifest(ctx, &fakeLister{err: denied}, "b", "p", "u", rr)
	require.NoError(t, err)
	require.NotNil(t, unseen)
	var w bytes.Buffer
	why := rootedEvidence("u", nil)
	require.NotEmpty(t, why, "u may be an ID a release before v0.51.0 made")

	for name, err := range map[string]error{
		"unseen": unseen.judge(&w, "b", "p", "u", why),
		"there":  rootedManifestThereError("b", "p", "u", "/p/uploads/u/", "/p/uploads/u/manifest.json.gz", rr),
	} {
		require.Error(t, err, name)
		msg := err.Error()
		grant := strings.Index(msg, "Run delete with a role that may read there: s3:GetObject on arn:aws:s3:::b//p/uploads/*")
		require.GreaterOrEqual(t, grant, 0, "%s: %s", name, msg)
		assert.Contains(t, msg[grant:], "Run it as a dry run first (--dry-run). If it says `Will delete upload: u`, it "+
			"read the upload's final manifest there: the upload is complete, and a version built on it may be there "+
			"too, so don't delete it unless you mean to remove that completed upload. Only `Will delete interrupted "+
			"upload:` or `Will delete upload with no manifest:` is of one that didn't complete", name)
		assert.Empty(t, w.String(), "%s: a refusal, no note", name)
	}
}
