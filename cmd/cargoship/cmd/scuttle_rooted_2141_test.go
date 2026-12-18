package cmd

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseRootedSweep_TheRootedRoot pins #2141 (c) at function level, on a
// stub lister. A v0.44.0–v0.51.1 resume of a state a release before v0.44.0
// saved for s3://b//p stored the data under /p/uploads/<id>/ and the
// manifest, which records "/p", under p/uploads/<id>/. A scuttle of p
// deleted the manifest, left the data billed with nothing naming it, closed
// the entry whole, and exited 0: refuseRootedSweep looked only at the root
// path.Join cleaned a prefix to, which a plain p has none of. It lists the
// upload's rooted roots now, /p/uploads/<id>/ and /p//uploads/<id>/ (and
// /x//y/uploads/<id>/ for x//y), and refuses while one holds objects or
// can't be listed, naming the root and the objects. A manifest that records
// p leaves what is there another upload's, as for the cleaned root.
func TestRefuseRootedSweep_TheRootedRoot(t *testing.T) {
	manifestOf := func(prefix string) []byte {
		t.Helper()
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: prefix, SourcePath: "/src",
			TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "uploads/V/shard-0/chunk-0.tar.zst", CompressedSize: 1}}}
		data, err := m.ToJSON()
		require.NoError(t, err)
		return data
	}
	const chunk = "/p/uploads/V/shard-0/chunk-0.tar.zst"
	for _, tc := range []struct {
		name   string
		sweep  string
		stored []string
		bodies map[string][]byte
		denied []string // prefixes S3 denies listing
		want   []string
	}{
		{name: "a resume of an upload to s3://b//p", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", chunk, "/p/uploads/V/shard-0/chunk-1.tar.zst"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")},
			want: []string{"refusing to scuttle s3://b/p/: upload V, whose manifest records the prefix \"/p\"",
				"objects of it are under s3://b//p/uploads/V/ (s3://b//p/uploads/V/shard-0/chunk-0.tar.zst, " +
					"s3://b//p/uploads/V/shard-0/chunk-1.tar.zst)", "Nothing was deleted",
				"cargoship scuttle --bucket b --prefix /p/uploads/V/"}},
		{name: "a resume of its sync to s3://b//p/", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", "/p//uploads/V/shard-0/chunk-0.tar.zst"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p/")},
			want: []string{"upload V, whose manifest records the prefix \"/p/\"", "objects of it are under s3://b//p//uploads/V/ (",
				"cargoship scuttle --bucket b --prefix /p//uploads/V/"}},
		{name: "a chunked upload to s3://b//x//y", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", "/x//y/uploads/V/shard-0/chunk-0.tar.zst"},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("/x//y")},
			want: []string{"upload V, whose manifest records the prefix \"/x//y\"", "objects of it are under s3://b//x//y/uploads/V/ (",
				"cargoship scuttle --bucket b --prefix /x//y/uploads/V/"}},
		{name: "an encrypted manifest", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.encrypted.json.gz", chunk},
			want: []string{"upload V, of which no final manifest under the prefix can be read to tell whether it records the " +
				"prefix \"/p\", and objects are under s3://b//p/uploads/V/, where a release before v0.52.0 stored an upload to " +
				"s3://b//p (s3://b//p/uploads/V/shard-0/chunk-0.tar.zst)"}},
		{name: "S3 denies listing the rooted root", sweep: "p/", denied: []string{"b//p/uploads/", "b//p/uploads/V/"},
			stored: []string{"p/uploads/V/manifest.json", chunk},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")},
			want: []string{"and the listing of where that release stored its objects failed", "AccessDenied",
				"(allow s3:ListBucket on the prefix /p/uploads/V/ to tell)"}},
		{name: "S3 denies listing the base, not the root, which is listed alone", sweep: "p/", denied: []string{"b//p/uploads/"},
			stored: []string{"p/uploads/V/manifest.json", chunk},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")},
			want: []string{"objects of it are under s3://b//p/uploads/V/ (s3://b//p/uploads/V/shard-0/chunk-0.tar.zst)",
				"cargoship scuttle --bucket b --prefix /p/uploads/V/"}},
		{name: "S3 denies listing the base, and the root listed alone holds nothing", sweep: "p/",
			denied: []string{"b//p/uploads/", "b//p//uploads/"}, stored: []string{"p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")}},
		{name: "another upload's objects at the base", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", "/p/uploads/W/shard-0/chunk-0.tar.zst"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")}},
		{name: "nothing under the rooted roots", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")}},
		{name: "an upload that records p: another's objects there", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", chunk},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p")}},
		{name: "a sweep of /p/, which holds the rooted root", sweep: "/p/",
			stored: []string{"/p/uploads/V/manifest.json", chunk}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 100, deniedPrefixes: map[string]bool{}, bodies: map[string]map[string][]byte{"b": tc.bodies}}
			for _, k := range tc.stored {
				f.put("b", k, 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			ctx := context.Background()
			before, err := listObjectsUnder(ctx, f, "b", []string{tc.sweep})
			require.NoError(t, err)
			for _, d := range tc.denied {
				f.deniedPrefixes[d] = true
			}
			err = refuseRootedSweep(ctx, f, "b", tc.sweep, maps.Keys(before))
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
		})
	}
}

// TestRefuseRootedSweep_ListsEachRootedBaseOnce pins the cost of #2141 (c)'s
// listings. Listing each upload's rooted roots, /p/uploads/<id>/ and
// /p//uploads/<id>/, made a sweep of a prefix with N uploads 2N LISTs more,
// for roots nearly always empty. Each base is listed once now, and only an
// upload found there has its root listed.
func TestRefuseRootedSweep_ListsEachRootedBaseOnce(t *testing.T) {
	const n = 40
	for _, tc := range []struct {
		name   string
		rooted bool // and upload U00 has an object under /p/uploads/U00/
		want   []string
	}{
		{name: "nothing rooted", want: []string{"b//p/uploads/", "b//p//uploads/"}},
		{name: "one upload's data at its rooted root", rooted: true,
			want: []string{"b//p/uploads/", "b//p/uploads/U00/", "b//p//uploads/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1000, bodies: map[string]map[string][]byte{"b": {}}}
			var keys []string
			for i := range n {
				id := fmt.Sprintf("U%02d", i)
				m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: "p", SourcePath: "/src"}
				data, err := m.ToJSON()
				require.NoError(t, err)
				k := "p/uploads/" + id + "/manifest.json"
				f.bodies["b"][k], keys = data, append(keys, k)
			}
			if tc.rooted {
				f.put("b", "/p/uploads/U00/shard-0/chunk-0.tar.zst", 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			require.NoError(t, refuseRootedSweep(context.Background(), f, "b", "p/", slices.Values(keys)),
				"each manifest records p: what is there is another upload's")
			var rooted []string
			for _, l := range f.listed {
				if strings.HasPrefix(l, "b//") {
					rooted = append(rooted, l)
				}
			}
			assert.Equal(t, tc.want, rooted, "the listings of the rooted roots")
		})
	}
}
