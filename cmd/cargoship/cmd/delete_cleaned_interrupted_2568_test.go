package cmd

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCleanedUploadRoots pins where a delete of an interrupted upload looks
// for its files under the prefix as path.Join cleaned it (#2568): its own
// upload root there, and, for one held rooted, the rooted one (#2143). A
// prefix path.Join leaves as it is, or cleans to the bucket root, has none,
// nor has an upload ID that isn't one key segment.
func TestCleanedUploadRoots(t *testing.T) {
	rooted := &rootedDelete{roots: []string{"/x//y/uploads/V/", "/x/y/uploads/V/"}, own: "/x//y/uploads/V/"}
	for _, tc := range []struct {
		name, prefix, id string
		rooted           *rootedDelete
		want             []string
	}{
		{name: "an interior //", prefix: "x//y", id: "V", want: []string{"x/y/uploads/V/"}},
		{name: "a . segment", prefix: "x/./y", id: "V", want: []string{"x/y/uploads/V/"}},
		{name: "held rooted", prefix: "x//y", id: "V", rooted: rooted, want: []string{"x/y/uploads/V/", "/x/y/uploads/V/"}},
		{name: "a prefix path.Join leaves", prefix: "x/y", id: "V"},
		{name: "a prefix path.Join cleans to the bucket root", prefix: "x/..", id: "V"},
		{name: "an ID that isn't one segment", prefix: "x//y", id: "V/W"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, cleanedUploadRoots(tc.prefix, tc.id, tc.rooted))
		})
	}
}

// TestPartialDataKeys_TakesItsFilesUnderItsCleanedRoot pins #2568's choice
// of keys: of a partial manifest's data objects, those under the upload's own
// roots, and its files in its own root under the prefix cleaned, which it
// records there. A copy's partial manifest, which records the original's ID,
// names the original's files there, and those aren't taken.
func TestPartialDataKeys_TakesItsFilesUnderItsCleanedRoot(t *testing.T) {
	m, files := claimsUploadV()
	for _, tc := range []struct {
		name, id string
		want     []string
	}{
		{name: "its own", id: "V", want: files},
		{name: "a copy's, which records another upload", id: "W", want: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := partialDataKeys(m, m.Prefix, uploadObjectKeys(m, m.Prefix), uploadRoots(m.Prefix, tc.id),
				cleanedUploadRoots(m.Prefix, tc.id, nil))
			assert.Equal(t, tc.want, got)
		})
	}
	t.Run("none without a cleaned root", func(t *testing.T) {
		assert.Empty(t, partialDataKeys(m, m.Prefix, uploadObjectKeys(m, m.Prefix), uploadRoots(m.Prefix, "V"), nil))
	})
}

// TestCleanedLeftovers pins which objects of an interrupted upload's files/
// root under the prefix cleaned a delete takes with it that the partial
// manifest doesn't name (#2568): those a resume's sweep takes there
// (manifest.IsCleanedLeftover), and none with a ".", ".." or empty segment
// below the root, nor any outside it.
func TestCleanedLeftovers(t *testing.T) {
	const root = "x/y/uploads/V/files/"
	listed := existingSet{
		root + "a.txt":                1,
		root + "late.txt":             1,
		root + "d/later.txt":          1,
		root + "./dot.txt":            1,
		root + "e//empty.txt":         1,
		"x/y/uploads/V/manifest.json": 1,
		"x/y/uploads/W/files/b.txt":   1,
	}
	assert.Equal(t, []string{root + "d/later.txt", root + "late.txt"}, cleanedLeftovers(listed, root, []string{root + "a.txt"}))
	assert.Nil(t, cleanedLeftovers(listed, "", nil), "no root, none")
}

// TestPrintCleanedFiles pins the plan's lines for the files a delete deletes
// under the prefix cleaned (#2568): those the manifest names there, and
// those an interrupted run left there that its partial manifest doesn't.
// Nothing else it deletes is named by them.
func TestPrintCleanedFiles(t *testing.T) {
	m, files := claimsUploadV()
	late := "x/y/uploads/V/files/late.txt"
	at := manifest.NewObjectKeys(m, m.Prefix)
	for _, tc := range []struct {
		name           string
		deleting, left []string
		want           string
	}{
		{name: "its files and one left", deleting: append(append([]string{"x//y/uploads/V/manifest.partial.json.gz"}, files...),
			late), left: []string{late},
			want: "   Collapsed prefix: 2 files of this upload where a direct upload before v0.52.0 stored them, under the prefix " +
				"with its // or . or .. collapsed; to be deleted with it\n" +
				"     - s3://b/x/y/uploads/V/files/a.txt\n" +
				"     - s3://b/x/y/uploads/V/files/b.txt\n" +
				"   Not in manifest:  1 object(s) under s3://b/x/y/uploads/V/files/ the partial manifest doesn't name, where a " +
				"direct upload of a release from v0.44.0 to v0.51.1 stored this upload's files: files its run stored there " +
				"after it last saved the partial manifest; deleted with it, by the rule a resume deletes them by\n" +
				"     - s3://b/x/y/uploads/V/files/late.txt\n"},
		{name: "one file", deleting: files[1:],
			want: "   Collapsed prefix: 1 file of this upload where a direct upload before v0.52.0 stored it, under the prefix " +
				"with its // or . or .. collapsed; to be deleted with it\n" +
				"     - s3://b/x/y/uploads/V/files/b.txt\n"},
		{name: "none there", deleting: []string{"x//y/uploads/V/manifest.partial.json.gz"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			printCleanedFiles(&b, "b", at, tc.deleting, tc.left, "x/y/uploads/V/files/")
			assert.Equal(t, tc.want, b.String())
		})
	}
}

// TestUploadManifestState_RefusesWhatARunWroteOutsideItsOwnRoots pins the
// #2572 review, I1: an object written within the quiet period under a root
// outside the upload's own that its delete takes objects from refuses the
// delete, and the refusal names that root, and every root it waits on. One
// written before doesn't, nor is it named as where the newest is.
func TestUploadManifestState_RefusesWhatARunWroteOutsideItsOwnRoots(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	old := now.Add(-time.Hour)
	st := uploadManifestState{saved: old, written: old, now: now}
	st.date("b", "/x//y/uploads/V/", old.Add(-time.Hour))
	assert.NoError(t, st.refusal("V"))
	assert.Empty(t, st.writtenAt)

	st.date("b", "x/y/uploads/V/", now.Add(-time.Minute))
	err := st.refusal("V")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "an object under s3://b/x/y/uploads/V/, where a run of a release before v0.52.0 stores "+
		"its objects, was written 1m0s ago, so the upload may still be running (one whose partial manifest can't be saved "+
		"shows only by the objects it stores)")
	assert.Contains(t, err.Error(), "retry once nothing under uploads/V/ or s3://b//x//y/uploads/V/ or "+
		"s3://b/x/y/uploads/V/ has been written for 5m0s")

	own := uploadManifestState{saved: old, written: now.Add(-time.Minute), now: now}
	own.date("b", "x/y/uploads/V/", old)
	require.Error(t, own.refusal("V"))
	assert.Contains(t, own.refusal("V").Error(), "an object under it was written 1m0s ago", "the newest is under its own")
}

// TestInterruptedOutsideRoots pins which roots outside its own a delete of
// an interrupted upload dates the objects of (the #2572 review, I1, N3), and
// which it can't go on without.
func TestInterruptedOutsideRoots(t *testing.T) {
	direct, files := claimsUploadV()
	chunked := &manifest.Manifest{UploadID: "V", Prefix: "x//y", TotalChunks: 1,
		Chunks: []manifest.ChunkEntry{{S3Key: "x//y/uploads/V/shard-0/chunk-0.tar.zst"}}}
	none := &manifest.Manifest{UploadID: "V", Prefix: "x//y"}
	rooted := &rootedDelete{roots: []string{"/x//y/uploads/V/", "/x/y/uploads/V/"}, own: "/x//y/uploads/V/"}
	for _, tc := range []struct {
		name     string
		m        *manifest.Manifest
		rooted   *rootedDelete
		keys     []string
		readable bool
		want     []string
		must     []string
	}{
		{name: "its files there", m: direct, keys: files, readable: true, want: []string{"x/y/uploads/V/"},
			must: []string{"x/y/uploads/V/"}},
		{name: "a direct upload's, none of its files there", m: direct, readable: true, want: []string{"x/y/uploads/V/"}},
		{name: "one that names nothing yet", m: none, readable: true, want: []string{"x/y/uploads/V/"}},
		{name: "a chunked upload's", m: chunked, readable: true},
		{name: "an unreadable partial manifest", m: none},
		{name: "held rooted", m: direct, rooted: rooted, readable: true, want: rooted.roots, must: rooted.roots},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, must := interruptedOutsideRoots(tc.m, "x//y", "V", tc.rooted, cleanedUploadRoots("x//y", "V", tc.rooted),
				tc.keys, tc.readable)
			assert.Equal(t, tc.want, got)
			for _, r := range got {
				assert.Equal(t, slices.Contains(tc.must, r), must[r], r)
			}
		})
	}
}

// TestMpuPlaces_NamesTheCleanedRoot pins how a delete names the root under
// the prefix cleaned whose multipart uploads it lists (the #2572 review,
// I1): in full, as it is no root under the prefix, and with no note that a
// grant on the prefix doesn't cover a rooted root, which it isn't.
func TestMpuPlaces_NamesTheCleanedRoot(t *testing.T) {
	p := mpuPlaces{bucket: "b", prefix: "x//y", uploadID: "V", cleaned: []string{"x/y/uploads/V/"}}
	keys := []string{"x/y/uploads/V/files/big.bin"}
	assert.Equal(t, "s3://b/x/y/uploads/V/", p.where(keys))
	assert.Equal(t, "arn:aws:s3:::b/x/y/uploads/V/*", p.grants(keys))
	assert.Equal(t, "uploads/V/ and s3://b/x/y/uploads/V/", p.where(append(keys, "x//y/uploads/V/shard-0/chunk-0.tar.zst")))
}

// TestPrintKeptUnderCleanedRoots pins the plan's lines for the objects a
// delete of an interrupted upload keeps under its roots under the prefix
// cleaned, by why it keeps them (the #2572 review, N4), and that it leaves
// the copies a resume kept, and the objects at other prior keys, to
// printCleanedCopies.
func TestPrintKeptUnderCleanedRoots(t *testing.T) {
	const root = "x/y/uploads/V/"
	nested, held, shaped := root+"files/wp/uploads/2024/a.txt", root+"files/b.txt", root+"shard-0/chunk-0.tar.zst"
	copied, other := root+"files/c.txt", "uploads/V/files/d.txt"
	var b strings.Builder
	rest := printKeptUnderCleanedRoots(&b, "b", []string{root}, []string{nested, held, shaped, copied, other},
		map[string]bool{nested: true, shaped: true}, map[string]bool{copied: false})
	assert.Equal(t, []string{copied, other}, rest)
	out := b.String()
	assert.Contains(t, out, "   Kept:             1 object(s) under s3://b/x/y/uploads/V/, each in an upload root below this "+
		"upload's there, so it may be another upload's: one stored at a prefix inside the files/ folder")
	assert.Contains(t, out, "     - s3://b/"+nested+"\n")
	assert.Contains(t, out, "   Kept:             1 object(s) under s3://b/x/y/uploads/V/ at keys shaped like an upload's "+
		"chunk or manifest; not deleted, since each may be the object of an upload stored there that has not saved its "+
		"manifest yet\n     - s3://b/"+shaped+"\n")
	assert.Contains(t, out, "   Kept:             1 object(s) under s3://b/x/y/uploads/V/; not deleted, since an upload's "+
		"manifest is stored in an upload root each is in, so it may be that upload's\n     - s3://b/"+held+"\n")
	assert.NotContains(t, out, copied)
	assert.NotContains(t, out, "such as a copy at the bucket root")

	b.Reset()
	assert.Equal(t, []string{held}, printKeptUnderCleanedRoots(&b, "b", nil, []string{held}, nil, nil), "a complete upload's")
	assert.Empty(t, b.String())
}

// TestSplitNamedByOthers_NamesAnUploadThatNamesTheCopyOfAFile pins the
// #2572 review, N2: an upload that names a key by the copy of its file a
// resume kept under the prefix cleaned (#2126) keeps it, and is named as
// the upload that does. The plan said "that other uploads name ()".
func TestSplitNamedByOthers_NamesAnUploadThatNamesTheCopyOfAFile(t *testing.T) {
	other := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "W", Bucket: "b", Prefix: "x//y",
		SourcePath: "/src", Files: []manifest.FileEntry{{Path: "/src/late.txt", S3Key: "x//y/uploads/V/files/late.txt", Size: 1}}}
	late := "x/y/uploads/V/files/late.txt"
	free, kept, by := splitNamedByOthers([]string{late, "x/y/uploads/V/files/e.txt"}, []*manifest.Manifest{other}, "x//y", "V")
	assert.Equal(t, []string{"x/y/uploads/V/files/e.txt"}, free)
	assert.Equal(t, []string{late}, kept)
	assert.Equal(t, []string{"W"}, by)
}

// TestKeepOthersOpen_KeepsWhatIsNoFileOfTheRoot pins the multipart uploads
// a delete keeps open under an upload's roots under the prefix cleaned
// without asking S3 (the #2574 review, F1): one at a key outside the root's
// files/, or with a "." or ".." segment there, may be another upload's. One
// under no root of them stays to be aborted.
func TestKeepOthersOpen_KeepsWhatIsNoFileOfTheRoot(t *testing.T) {
	const cleaned, rooted = "x/y/uploads/V/", "/x/y/uploads/V/"
	mpu := func(key string) types.MultipartUpload { return types.MultipartUpload{Key: aws.String(key)} }
	outside, dotted, own := rooted+"big.bin", cleaned+"files/a/../big.bin", "x//y/uploads/V/shard-0/chunk-0.tar.zst"
	open := openUploads{stale: []types.MultipartUpload{mpu(outside), mpu(dotted), mpu(own)}}
	kept, err := keepOthersOpen(t.Context(), nil, &manifest.Manifest{}, []string{cleaned, rooted}, &open)
	require.NoError(t, err)
	assert.Equal(t, []string{outside, dotted}, mpuKeys(kept))
	assert.Equal(t, []string{own}, mpuKeys(open.stale))

	open = openUploads{stale: []types.MultipartUpload{mpu(outside)}}
	kept, err = keepOthersOpen(t.Context(), nil, &manifest.Manifest{}, nil, &open)
	require.NoError(t, err)
	assert.Empty(t, kept, "one of an upload that isn't held rooted, nor takes files from there, is aborted as before")
	assert.Equal(t, []string{outside}, mpuKeys(open.stale))
}

// TestPrintKeptOpen_NamesEachRoot pins the plan's "Not aborted:" line for
// the multipart uploads a delete keeps open (the #2574 review, F1): one for
// each root it keeps one under, and none for another.
func TestPrintKeptOpen_NamesEachRoot(t *testing.T) {
	const cleaned, rooted = "x/y/uploads/V/", "/x/y/uploads/V/"
	kept := []types.MultipartUpload{{Key: aws.String(rooted + "big.bin")}, {Key: aws.String(rooted + "files/sub/uploads/B/c.bin")}}
	var b strings.Builder
	printKeptOpen(&b, "b", []string{cleaned, rooted}, kept)
	assert.Equal(t, "   Not aborted:      2 multipart upload(s) under s3://b//x/y/uploads/V/ that may be another upload's: one "+
		"in an upload root below this upload's there, or in one that holds an upload's manifest, or at a key outside its "+
		"files/ or with a \".\", \"..\" or empty segment there; S3 bills their parts until they are aborted\n"+
		"     - s3://b//x/y/uploads/V/big.bin\n     - s3://b//x/y/uploads/V/files/sub/uploads/B/c.bin\n", b.String())

	b.Reset()
	printKeptOpen(&b, "b", []string{cleaned, rooted}, nil)
	assert.Empty(t, b.String())
}

// TestFilesRootOf pins where a delete takes an upload's files to be under
// one of its roots under the prefix cleaned, to judge a multipart upload
// there by (the #2574 review, N-b): the root itself when the manifest names
// a file directly under it, as a release before v0.44.0 stored one, and its
// files/ otherwise.
func TestFilesRootOf(t *testing.T) {
	const root = "/x/y/uploads/V/"
	of := func(keys ...string) *manifest.Manifest {
		m := &manifest.Manifest{}
		for _, k := range keys {
			m.Files = append(m.Files, manifest.FileEntry{S3Key: k})
		}
		return m
	}
	for _, tc := range []struct {
		name string
		m    *manifest.Manifest
		want string
	}{
		{name: "a release before v0.44.0", m: of(root+"a.txt", root+"d/b.txt"), want: root},
		{name: "a release from v0.44.0", m: of(root+"files/a.txt", root+"files/d/b.txt"), want: root + "files/"},
		{name: "a resume of a state a release before v0.44.0 saved", m: of(root+"files/a.txt", root+"d/b.txt"), want: root},
		{name: "files under another root", m: of("x//y/uploads/V/files/a.txt"), want: root + "files/"},
		{name: "no file yet", m: of(), want: root + "files/"},
		{name: "no manifest", want: root + "files/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, filesRootOf(tc.m, root))
		})
	}
}
