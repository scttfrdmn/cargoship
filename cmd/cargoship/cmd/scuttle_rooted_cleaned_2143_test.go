package cmd

import (
	"context"
	"maps"
	"strings"
	"testing"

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
	// manifestAs is a manifest of upload id that records prefix.
	manifestAs := func(id, prefix string) []byte {
		t.Helper()
		// #2141 (c) review: a manifest that records x//y names its file under
		// x/y/uploads/V/, where such an upload stored it. One that named it
		// under the rooted root would be held by what is there.
		key := root + "files/a.txt"
		if !manifest.IsRootedPrefix(prefix) {
			key = strings.TrimPrefix(key, "/")
		}
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: prefix, SourcePath: "/src",
			TotalFiles: 1, Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: key, Size: 1}}}
		data, err := m.ToJSON()
		require.NoError(t, err)
		return data
	}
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
		gets   bool // whether a manifest is read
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
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("x//y"), another: manifestAs("A", "/x/y")}, gets: true},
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
			bodies: map[string][]byte{"x/y/uploads/V/manifest.json": manifestOf("x/y"), another: manifestAs("A", "/x/y")}, gets: true},
		{name: "a prefix path.Join leaves, and its own manifest there that records /x/y", sweep: "x/y/",
			stored: []string{"x/y/uploads/V/manifest.json", root + "files/a.txt", another},
			bodies: map[string][]byte{"x/y/uploads/V/manifest.json": manifestOf("x/y"), another: manifestOf("/x/y")}, gets: true,
			want: []string{"upload V, whose manifest records the prefix \"x/y\" and names nothing under its rooted roots, but " +
				"objects there are shaped as an upload's own", "Nothing was deleted"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{deniedPrefixes: map[string]bool{}, bodies: map[string]map[string][]byte{"b": tc.bodies}}
			for _, k := range tc.stored {
				f.put("b", k, 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			ctx := context.Background()
			before, err := listObjectsUnder(ctx, f, "b", []string{tc.sweep})
			require.NoError(t, err)
			if tc.denied != "" {
				f.deniedPrefixes[tc.denied] = true
			}
			err = refuseRootedSweep(ctx, f, fakeSweepManifests(f), "b", tc.sweep, maps.Keys(before))
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				for _, w := range tc.want {
					assert.Contains(t, err.Error(), w)
				}
			}
			assert.Equal(t, tc.gets, len(f.got) > 0, "manifests read: %v", f.got)
		})
	}
}
