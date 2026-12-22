package cmd

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseRootedCleanedSweep pins the #2161 review's scuttle refusal at
// function level, on a stub lister: the emulator stored x//y/k and x/y/k at
// one path before v0.136.0 (#2142). A sweep of a prefix path.Join changes
// refuses while the root a release before v0.44.0 stored a direct upload's
// files in for s3://b//<prefix> (manifest.RootedCleanedRoot) holds objects or
// can't be listed, unless the upload's manifest, read, records another prefix
// than the rooted one: what is there is then another upload's. One whose final
// manifest can't be read, or isn't under the prefix, is refused: nothing tells
// whose they are. A sweep that holds that root too, or of the whole bucket,
// isn't refused.
func TestRefuseRootedCleanedSweep(t *testing.T) {
	const root = "/x/y/uploads/V/"
	// another is the manifest of another upload, stored in the rooted root:
	// #2656, the listing shows what is there is that upload's.
	const another = root + "manifest.json"
	// fileBytes is the file a.txt, as a direct upload stored it under the
	// root, and file its key there.
	fileBytes := []byte("cargoship-test 2713 a.txt")
	const file = root + "files/a.txt"
	// manifestRecording is a manifest of upload id that records prefix and
	// its file a.txt as f records it, at its key under the root.
	manifestRecording := func(id, prefix string, f manifest.FileEntry) []byte {
		t.Helper()
		// #2141 (c) review: a manifest that records x//y names its file under
		// x/y/uploads/V/, where such an upload stored it. One that named it
		// under the rooted root would be held by what is there.
		f.Path, f.S3Key = "/src/a.txt", file
		if !manifest.IsRootedPrefix(prefix) {
			f.S3Key = strings.TrimPrefix(f.S3Key, "/")
		}
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: prefix, SourcePath: "/src",
			TotalFiles: 1, ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256, Files: []manifest.FileEntry{f}}
		data, err := m.ToJSON()
		require.NoError(t, err)
		return data
	}
	// manifestAs is a manifest of upload id that records prefix, and a.txt
	// as fileBytes: a copy of it, stored there, holds it (#2713 review).
	manifestAs := func(id, prefix string) []byte {
		t.Helper()
		return manifestRecording(id, prefix, manifest.FileEntry{Size: int64(len(fileBytes)), Checksum: sha256Hex2713(fileBytes)})
	}
	vBytes := []byte("cargoship-test 2713 V's a.txt")
	// checkXY is how a refusal says to go on from what is held under the
	// root while upload A's manifest is there (#2713 review).
	const checkXY = "Check whose the objects held under s3://b//x/y/uploads/V/ are, and don't scuttle that root: it holds the " +
		"manifest of another upload. If s3://b//x/y/uploads/V/manifest.json, of upload \"A\", isn't a genuine upload's " +
		"manifest, delete it. If it is, move that upload's copy out of s3://b//x/y/uploads/V/ first, its manifest and every " +
		"object it names, held or not, to a prefix where no upload is stored: list that prefix first, to check that it is empty"
	manifestOf := func(prefix string) []byte {
		t.Helper()
		return manifestAs("V", prefix)
	}
	for _, tc := range []struct {
		name   string
		sweep  string
		stored []string
		bodies map[string][]byte
		denied string // a prefix S3 denies listing
		want   []string
		// notWant is what the refusal doesn't say (#2713 review).
		notWant []string
		gets    bool // whether a manifest is read
		// etags is the ETag S3 lists of an object, and glacier each object
		// stored in GLACIER, not restored (#2713 review round 2).
		etags   map[string]string
		glacier []string
	}{
		{name: "a resume of a v0.43.1 upload to s3://b//x//y", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", root + "files/a.txt"},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("/x//y")}, gets: true,
			// #2141 (c) review, N4: its delete deletes what is there, and
			// records that in the budget store.
			want: []string{"refusing to scuttle s3://b/x//y/: upload V, whose manifest records the prefix \"/x//y\"",
				"objects of it are under s3://b//x/y/uploads/V/", "Nothing was deleted",
				"cargoship delete s3://b/x//y/uploads/V"}},
		{name: "nothing under that root", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json"},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("/x//y")}},
		// #2667 review round 4, finding 8: another upload's is a final
		// manifest there that can be read and records the rooted prefix
		// whose root it is, "/x/y" for /x/y/uploads/V/.
		{name: "an upload that records x//y: another's objects there", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", root + "files/a.txt", another},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y"), another: manifestAs("A", "/x/y"),
				file: fileBytes}, gets: true},
		// #2713 review: a key alone shows nothing. Another upload's manifest
		// there shows V's file its own only at the size, and the ETag where
		// it records one, the listing shows. Round 2: each object held is
		// named with why, and no command deletes anything there, since a
		// copy, or SSE-KMS, gives an object a new ETag over the same bytes.
		// None is read: an object is judged by the listing alone.
		{name: "an upload that records x//y, and another's manifest there that names its file at another size", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", file, another},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y"), file: vBytes,
				another: manifestRecording("A", "/x/y", manifest.FileEntry{Size: int64(len(vBytes)) + 1, Checksum: sha256Hex2713(vBytes)})},
			gets: true,
			want: []string{"aren't named by the manifest of another upload stored there (s3://b//x/y/uploads/V/manifest.json, of " +
				"upload \"A\"), at the size the listing shows", fmt.Sprintf("(\"s3://b/%s\", which the manifest of upload \"A\" records at %d "+
				"bytes, where S3 lists %d)", file, len(vBytes)+1, len(vBytes)), "Nothing was deleted", checkXY},
			notWant: []string{"delete-object", "cargoship scuttle --bucket b --prefix /x/y/uploads/V/"}},
		{name: "an upload that records x//y, and another's manifest there that names its file at another ETag", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", file, another},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y"), file: vBytes,
				another: manifestRecording("A", "/x/y", manifest.FileEntry{Size: int64(len(vBytes)), Checksum: sha256Hex2713(vBytes),
					ObjectETag: "\"0123456789abcdef0123456789abcdef\""})},
			etags: map[string]string{file: "\"fedcba9876543210fedcba9876543210\""},
			gets:  true,
			want: []string{"(\"s3://b/" + file + "\", which the manifest of upload \"A\" records at the ETag " +
				"\"0123456789abcdef0123456789abcdef\", where S3 lists \"fedcba9876543210fedcba9876543210\")", checkXY},
			notWant: []string{"delete-object", "cargoship scuttle --bucket b --prefix /x/y/uploads/V/"}},
		{name: "an upload that records x//y, and another's manifest there that names its file at an ETag S3 lists none of",
			sweep:  "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", file, another},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y"), file: vBytes,
				another: manifestRecording("A", "/x/y", manifest.FileEntry{Size: int64(len(vBytes)), Checksum: sha256Hex2713(vBytes),
					ObjectETag: "\"0123456789abcdef0123456789abcdef\""})},
			gets: true,
			want: []string{"(\"s3://b/" + file + "\", which the manifest of upload \"A\" records at the ETag " +
				"\"0123456789abcdef0123456789abcdef\", where S3 lists none)", checkXY},
			notWant: []string{"delete-object", "cargoship scuttle --bucket b --prefix /x/y/uploads/V/"}},
		// A genuine copy is credited whether or not its manifest records a
		// checksum (--no-file-checksums), and whatever class its objects are
		// in. The residual: one who may list, HEAD or GET V's file, or who
		// knows its size, can record its size, leaving the ETag out,
		// whatever checksum it records, which leaves V's file billed with
		// nothing naming it, but deletes nothing of it.
		{name: "an upload that records x//y, and another's manifest there that names its file recording no checksum", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", file, another},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y"), file: vBytes,
				another: manifestRecording("A", "/x/y", manifest.FileEntry{Size: int64(len(vBytes))})},
			gets: true},
		{name: "an upload that records x//y, and another's manifest there that names its file with another checksum",
			sweep:  "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", file, another},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y"), file: vBytes,
				another: manifestRecording("A", "/x/y", manifest.FileEntry{Size: int64(len(vBytes)), Checksum: sha256Hex2713(fileBytes)})},
			gets: true},
		{name: "an upload that records x//y, and a copy of another there whose file is in GLACIER, at its ETag", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", file, another},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y"), file: fileBytes,
				another: manifestRecording("A", "/x/y", manifest.FileEntry{Size: int64(len(fileBytes)), Checksum: sha256Hex2713(fileBytes),
					ObjectETag: "\"0123456789abcdef0123456789abcdef\""})},
			etags: map[string]string{file: "\"0123456789abcdef0123456789abcdef\""}, glacier: []string{file}, gets: true},
		{name: "an upload that records x//y, and a manifest there that records /x//y", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", root + "files/a.txt", another},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y"), another: manifestAs("A", "/x//y")}, gets: true,
			want: []string{"upload V, whose manifest records the prefix \"x//y\" and names nothing under its rooted roots, but " +
				"objects there are shaped as an upload's own", "Nothing was deleted"}},
		// #2667 review round 5, B9: a manifest of upload V itself there shows
		// the file V's, not another upload's.
		{name: "an upload that records x//y, and its own manifest there that records /x/y", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", root + "files/a.txt", another},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y"), another: manifestOf("/x/y")}, gets: true,
			want: []string{"upload V, whose manifest records the prefix \"x//y\" and names nothing under its rooted roots, but " +
				"objects there are shaped as an upload's own", "Nothing was deleted"}},
		{name: "an upload that records x//y, and a partial manifest there", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", root + "files/a.txt", root + manifest.PartialManifestFileNameGZ},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y")}, gets: true,
			want: []string{"upload V, whose manifest records the prefix \"x//y\" and names nothing under its rooted roots, but " +
				"objects there are shaped as an upload's own", "Nothing was deleted"}},
		// #2656: anyone who may PutObject under x//y can store a manifest
		// again that records it, so the listing tells whose a file there is.
		{name: "an upload that records x//y, and no other upload's manifest there", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", root + "files/a.txt"},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y")}, gets: true,
			want: []string{"upload V, whose manifest records the prefix \"x//y\" and names nothing under its rooted roots, but " +
				"objects there are shaped as an upload's own", "Nothing was deleted"}},
		{name: "a manifest that can't be read", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", root + "files/a.txt"}, gets: true,
			want: []string{"upload V, whose manifest \"s3://b/x//y/uploads/V/manifest.json\" can't be read to tell whether it " +
				"records the prefix \"/x//y\"", "and objects are under s3://b//x/y/uploads/V/"}},
		// #2141 (c) review: an interrupted upload is judged by its partial
		// manifest.
		{name: "a partial manifest alone, which can't be read", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.partial.json.gz", root + "files/a.txt"},
			want: []string{"upload V, whose partial manifest \"s3://b/x//y/uploads/V/manifest.partial.json.gz\" can't be read " +
				"to tell whether it records the prefix \"/x//y\""}},
		{name: "a partial manifest alone, which records /x//y", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.partial.json.gz", root + "files/a.txt"},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.partial.json.gz": manifestOf("/x//y")},
			want:   []string{"upload V, whose partial manifest records the prefix \"/x//y\""}},
		{name: "a partial manifest alone, which records x//y", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.partial.json.gz", root + "files/a.txt"},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.partial.json.gz": manifestOf("x//y")},
			want: []string{"upload V, whose partial manifest records the prefix \"x//y\" and names nothing under its rooted " +
				"roots, but objects there are shaped as an upload's own"}},
		{name: "S3 denies listing that root", sweep: "x//y/", denied: "b/" + root,
			stored: []string{"x//y/uploads/V/manifest.json", root + "files/a.txt"},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("/x//y")}, gets: true,
			want: []string{"and the listing of where that release stored its objects failed", "AccessDenied"}},
		{name: "a prefix path.Join joins to the bucket root", sweep: "x/../",
			stored: []string{"x/../uploads/V/manifest.json", "/uploads/V/files/a.txt"},
			bodies: map[string][]byte{"x/../uploads/V/manifest.json": manifestOf("/x/..")}, gets: true,
			want: []string{"upload V, whose manifest records the prefix \"/x/..\"", "objects of it are under s3://b//uploads/V/",
				"cargoship scuttle --bucket b --prefix /uploads/V/"}},
		{name: "a sweep that holds that root too", sweep: "/",
			stored: []string{"/x//y/uploads/V/manifest.json", root + "files/a.txt"}},
		{name: "the whole bucket", sweep: "",
			stored: []string{"x//y/uploads/V/manifest.json", root + "files/a.txt"}},
		// #2141 (c): /x/y/uploads/V/ is the rooted root of x/y, listed now,
		// and an upload that records x/y has nothing of its own there.
		{name: "a prefix path.Join leaves", sweep: "x/y/",
			stored: []string{"x/y/uploads/V/manifest.json", root + "files/a.txt", another},
			bodies: map[string][]byte{"x/y/uploads/V/manifest.json": manifestOf("x/y"), another: manifestAs("A", "/x/y"),
				file: fileBytes}, gets: true},
		{name: "a prefix path.Join leaves, and its own manifest there that records /x/y", sweep: "x/y/",
			stored: []string{"x/y/uploads/V/manifest.json", root + "files/a.txt", another},
			bodies: map[string][]byte{"x/y/uploads/V/manifest.json": manifestOf("x/y"), another: manifestOf("/x/y")}, gets: true,
			want: []string{"upload V, whose manifest records the prefix \"x/y\" and names nothing under its rooted roots, but " +
				"objects there are shaped as an upload's own", "Nothing was deleted"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{deniedPrefixes: map[string]bool{}, bodies: map[string]map[string][]byte{"b": tc.bodies}}
			for _, k := range tc.stored {
				size := int64(1)
				if body, ok := tc.bodies[k]; ok {
					size = int64(len(body)) // #2713 review: as a copy's manifest records it
				}
				class := s3types.ObjectStorageClassStandard
				if slices.Contains(tc.glacier, k) {
					class = s3types.ObjectStorageClassGlacier
				}
				f.put("b", k, size, class, cleanedAt)
				if etag, ok := tc.etags[k]; ok {
					f.objects["b"][len(f.objects["b"])-1].ETag = aws.String(etag)
				}
			}
			ctx := context.Background()
			before, err := listObjectsUnder(ctx, f, "b", []string{tc.sweep})
			require.NoError(t, err)
			if tc.denied != "" {
				f.deniedPrefixes[tc.denied] = true
			}
			err = refuseRootedSweep(ctx, archivedGetter{f, tc.glacier}, fakeSweepManifests(f), "b", tc.sweep, maps.Keys(before))
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				for _, w := range tc.want {
					assert.Contains(t, err.Error(), w)
				}
				for _, w := range tc.notWant {
					assert.NotContains(t, err.Error(), w)
				}
			}
			assert.Equal(t, tc.gets, len(f.got) > 0, "manifests read: %v", f.got)
			// #2713 review round 2: only manifests are read; an object there
			// is judged by the listing.
			for _, k := range f.got {
				assert.True(t, manifest.IsManifestObjectName(path.Base(k)), "%s is read", k)
			}
		})
	}
}
