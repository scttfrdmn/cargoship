package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/s3list/s3listtest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// failingLister3010 answers every listing with err.
type failingLister3010 struct{ err error }

func (l failingLister3010) ListObjectsV2(context.Context, *s3.ListObjectsV2Input,
	...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	return nil, l.err
}

// manifest3010 is upload A's manifest under p, its chunk at its own key,
// with a chunk and a file at each of extra, keyed as given.
func manifest3010(extra ...string) *manifest.Manifest {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Prefix: "p", Bucket: "b", ShardCount: 2,
		Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}}}
	keys := append([]string{"uploads/A/shard-0/chunk-0.tar.zst"}, extra...)
	for i, k := range keys {
		m.Chunks = append(m.Chunks, manifest.ChunkEntry{ID: i, S3Key: k})
		m.Files = append(m.Files, manifest.FileEntry{Path: k + ".dat", Size: 1, ChunkID: i, S3Key: k})
	}
	m.TotalChunks, m.TotalFiles = len(m.Chunks), int64(len(m.Files))
	return m
}

// TestBalanceTakenKeys pins which chunks a balance takes as its upload's
// own (#3010), resolved as it resolves them: those whose key names the
// upload, or names none in a manifest wholly its upload's. Another upload's
// chunk, which a balance leaves where it is (#2659), and a direct upload's
// files, which no chunk holds, are none.
func TestBalanceTakenKeys(t *testing.T) {
	m := manifest3010("p/sub/uploads/C/shard-0/chunk-0.tar.zst", "uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst")
	assert.Equal(t, []string{"p/sub/uploads/C/shard-0/chunk-0.tar.zst", "p/uploads/A/shard-0/chunk-0.tar.zst",
		"p/uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst"}, balanceTakenKeys(m))

	other := manifest3010("uploads/B/shard-0/chunk-0.tar.zst")
	assert.Equal(t, []string{"p/uploads/A/shard-0/chunk-0.tar.zst"}, balanceTakenKeys(other),
		"another upload's chunk under the prefix is none")

	direct := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Prefix: "p",
		Files: []manifest.FileEntry{{Path: "a.txt", Size: 1, S3Key: "p/a.txt"}}}
	assert.Empty(t, balanceTakenKeys(direct), "a direct upload's files")
}

// TestRefuseBalanceForeign pins #3010's check before a balance plans: a
// chunk the manifest takes as its upload's own outside that upload's roots,
// in a nested upload root that holds that upload's manifest, or in, or
// beside, one that holds only its chunks (the #3010 review, round 2, 2),
// at its key or at its pre-#1012 slashed twin, where a balance reads it when
// S3 doesn't hold it at its key (round 2, 3 and 4), refuses it, named, with
// commands that run as given (round 2, 1); and a listing that fails refuses
// it, saying what to allow (round 2, 5).
func TestRefuseBalanceForeign(t *testing.T) {
	ctx := context.Background()
	src := manifest.ManifestSource{Key: "p/uploads/A/manifest.json.gz"}
	srv := s3listtest.NewServer(t, s3listtest.Keys("p/uploads/A/manifest.json.gz", "p/uploads/A/shard-0/chunk-0.tar.zst",
		"p/uploads/A/x/uploads/B/manifest.json.gz", "p/uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst",
		"p/uploads/A/y/uploads/D/shard-0/chunk-0.tar.zst", "p/sub/uploads/C/manifest.json.gz",
		"p//uploads/A/z/uploads/E/manifest.json.gz", "p//uploads/A/z/uploads/E/shard-0/chunk-0.tar.zst"), nil)

	assert.NoError(t, refuseBalanceForeign(ctx, srv.Client(), "b", "p", manifest3010(), src),
		"an upload whose chunks are in its own root")

	refusal := refuseBalanceForeign(ctx, srv.Client(), "b", "p", manifest3010("p/sub/uploads/C/shard-0/chunk-0.tar.zst",
		"q/x.bin", "uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst", "uploads/A/y/uploads/D/shard-0/chunk-0.tar.zst",
		"uploads/A/z/uploads/E/shard-0/chunk-0.tar.zst"), src)
	require.Error(t, refusal)
	msg := refusal.Error()
	for _, want := range []string{
		"refusing to balance upload A, so nothing was read or written: its manifest names 5 chunk(s)",
		"s3://b/p/uploads/A/,",
		"- s3://b/p/sub/uploads/C/shard-0/chunk-0.tar.zst: outside this upload's root, in the upload root " +
			"s3://b/p/sub/uploads/C/\n",
		"- s3://b/p/q/x.bin: outside this upload's root, in no upload root",
		"- s3://b/p/uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst: that is in s3://b/p/uploads/A/x/uploads/B/, the " +
			"root of another upload, whose manifest is stored there",
		"- s3://b/p/uploads/A/y/uploads/D/shard-0/chunk-0.tar.zst: that is in, or beside, " +
			"s3://b/p/uploads/A/y/uploads/D/, an upload root inside this upload's own that holds shard-0/chunk-0.tar.zst",
		"- s3://b/p/uploads/A/z/uploads/E/shard-0/chunk-0.tar.zst, which a balance may read at " +
			"s3://b/p//uploads/A/z/uploads/E/shard-0/chunk-0.tar.zst: that is in s3://b/p//uploads/A/z/uploads/E/, the " +
			"root of another upload, whose manifest is stored there",
		"aws s3api head-object --bucket b --key p/uploads/A/manifest.json.gz",
		"where S3 doesn't hold it there, the balance reads, and takes, the object at the other key",
		"\n  cargoship list s3://b/p/sub/uploads/C\n",
		"\n  cargoship list s3://b/p/uploads/A/x/uploads/B\n",
		"\n  cargoship list s3://b/p/uploads/A/y/uploads/D\n",
		"\n  cargoship list s3://b/p//uploads/A/z/uploads/E\n",
		"aws s3 ls --recursive s3://b/p/uploads/A/y/uploads/D/",
		"aws s3api list-multipart-uploads --bucket b --prefix p/uploads/A/y/uploads/D/",
		"What to do: don't balance this upload",
		"aws s3api list-object-versions --bucket b --prefix p/uploads/A/manifest.json.gz lists those",
		balanceContainedIssue,
	} {
		assert.Contains(t, msg, want)
	}
	assert.NotContains(t, msg, "cargoship list s3://b/p/sub ", "list takes an upload's URL, not a dataset's")
	assert.Less(t, strings.Index(msg, "To tell whether the manifest is genuine"), strings.Index(msg, "What to do"),
		"how to tell the manifest is genuine comes first")

	err := refuseBalanceForeign(ctx, failingLister3010{errors.New("AccessDenied")}, "b", "p", manifest3010(), src)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to balance upload A, so nothing was read or written: unable to tell")
	assert.Contains(t, err.Error(), "AccessDenied")
	assert.Contains(t, err.Error(), "Allow s3:ListBucket on the prefixes s3://b/p/uploads/A/ and s3://b/p//uploads/A/, "+
		"and those under them, and run the balance again, as a dry run first")
}

// TestRefuseBalanceForeign_PriorKeys pins the #3010 review, round 2, 3, for
// a chunk balance made before #1637 under the prefix "uploads": its key
// before #1637 is in the bucket root's uploads/<id>/, outside the upload's
// roots, where a balance reads it when S3 doesn't hold it at its key. One
// there that holds a manifest, as the same upload copied there does,
// refuses it; one that holds none doesn't, and the deletes keep it
// (keepVacated).
func TestRefuseBalanceForeign_PriorKeys(t *testing.T) {
	ctx := context.Background()
	const chunk = "uploads/A/shard-0/chunk-rebalance-0.tar.zst"
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Prefix: "uploads", Bucket: "b",
		ShardCount: 2, Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: chunk}},
		Files:  []manifest.FileEntry{{Path: "a.dat", Size: 1, S3Key: chunk}}, TotalChunks: 1, TotalFiles: 1}
	cs := balanceReadKeys(m)
	require.Len(t, cs, 1)
	require.Contains(t, cs[0].at, chunk, "its key before #1637 is the key it records")
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}

	srv := s3listtest.NewServer(t, s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk), nil)
	assert.NoError(t, refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src),
		"a root there that holds no manifest")

	srv = s3listtest.NewServer(t, s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk,
		"uploads/A/manifest.json.gz"), nil)
	err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "- s3://b/uploads/uploads/A/shard-0/chunk-rebalance-0.tar.zst, which a balance may "+
		"read at s3://b/"+chunk+": that is in s3://b/uploads/A/, the root of another upload, whose manifest is stored there")
	assert.Contains(t, err.Error(), "\n  cargoship list s3://b/uploads/A\n")
}

// TestBalanceForeignRefusal_ListsTen: the refusal names the first ten.
func TestBalanceForeignRefusal_ListsTen(t *testing.T) {
	var found []balanceForeignKey
	for i := range 12 {
		found = append(found, balanceForeignKey{key: "q/" + string(rune('a'+i))})
	}
	msg := balanceForeignRefusal("b", "A", "p/uploads/A/", "p/uploads/A/manifest.json.gz", found).Error()
	assert.Contains(t, msg, "s3://b/q/j:")
	assert.NotContains(t, msg, "s3://b/q/k:")
	assert.Contains(t, msg, "... and 2 more")
}

// TestKeepVacated pins #3010's look before the deletes: a vacated chunk in,
// or beside, an upload root nested in the upload's own that holds what
// CargoShip writes in one is kept, and said; so is one outside the upload's
// own roots, as one read at its key before #1637 is (the #3010 review,
// round 2), each named, with how to check it; the upload's own are deleted;
// and a listing that fails keeps them all, each named, saying what to allow.
func TestKeepVacated(t *testing.T) {
	ctx := context.Background()
	own := uploadRoots("p", "A")
	nested := "p/uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst"
	beside := "p/uploads/A/x/b.dat"
	mine := "p/uploads/A/shard-0/chunk-0.tar.zst"
	prior := "uploads/A/shard-0/chunk-rebalance-0.tar.zst"
	srv := s3listtest.NewServer(t, s3listtest.Keys("p/uploads/A/manifest.json.gz", mine, nested, beside, prior), nil)

	rest, outside, kept, touched, err := keepVacated(ctx, srv.Client(), "b", "p", own, []string{mine, nested, beside, prior})
	require.NoError(t, err)
	assert.Equal(t, []string{mine}, rest)
	assert.Equal(t, []string{prior}, outside)
	assert.Equal(t, []string{nested, beside}, kept)
	require.Len(t, touched.roots, 1)
	assert.Equal(t, "p/uploads/A/x/uploads/B/", touched.roots[0].root)

	rest, outside, kept, _, err = keepVacated(ctx, srv.Client(), "b", "p", own, []string{mine})
	require.NoError(t, err)
	assert.Equal(t, []string{mine}, rest)
	assert.Empty(t, outside)
	assert.Empty(t, kept)

	var w bytes.Buffer
	assert.Equal(t, []string{mine}, keepVacatedOrSay(ctx, &w, srv.Client(), "b", "p", own, []string{mine, nested, prior}))
	out := w.String()
	for _, want := range []string{
		"Warning: left 1 vacated chunk(s) in place, which may be another upload's",
		"- s3://b/p/uploads/A/x/uploads/B/, which holds shard-0/chunk-0.tar.zst",
		"- s3://b/" + nested,
		"aws s3 ls --recursive s3://b/p/uploads/A/x/uploads/B/",
		"Only once you are sure none is may you remove them by hand",
		"Warning: left 1 vacated chunk(s) in place, at keys outside this upload's own root, s3://b/p/uploads/A/",
		"- s3://b/" + prior + "\n",
		"aws s3api head-object --bucket b --key " + prior,
		"\n  cargoship list s3://b/uploads/A\n",
		"Only once you are sure nothing but this upload ever stored it may you remove it by hand",
	} {
		assert.Contains(t, out, want)
	}
	assert.Less(t, strings.Index(out, "Check each root"), strings.Index(out, "remove them by hand"))
	assert.Less(t, strings.Index(out, "Check each before you remove it"), strings.Index(out, "remove it by hand"))

	w.Reset()
	assert.Nil(t, keepVacatedOrSay(ctx, &w, failingLister3010{errors.New("AccessDenied")}, "b", "p", own,
		[]string{mine}), "a listing that fails keeps them all")
	assert.Contains(t, w.String(), "so each is left in place: ")
	assert.Contains(t, w.String(), "AccessDenied")
	assert.Contains(t, w.String(), "Allow s3:ListBucket on the prefixes s3://b/p/uploads/A/ and s3://b/p//uploads/A/")
	assert.Contains(t, w.String(), "- s3://b/"+mine, "each named")

	rest, outside, kept, _, err = keepVacated(ctx, failingLister3010{errors.New("x")}, "b", "p", own, nil)
	require.NoError(t, err, "nothing to delete lists nothing")
	assert.Empty(t, rest)
	assert.Empty(t, outside)
	assert.Empty(t, kept)
}
