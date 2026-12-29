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
// or in a nested upload root that holds that upload's manifest, refuses it,
// named; one in a nested root that holds no manifest is left to the look
// before the deletes (keepNestedVacated); and a listing that fails is the
// check's error.
func TestRefuseBalanceForeign(t *testing.T) {
	ctx := context.Background()
	src := manifest.ManifestSource{Key: "p/uploads/A/manifest.json.gz"}
	srv := s3listtest.NewServer(t, s3listtest.Keys("p/uploads/A/manifest.json.gz", "p/uploads/A/shard-0/chunk-0.tar.zst",
		"p/uploads/A/x/uploads/B/manifest.json.gz", "p/uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst",
		"p/uploads/A/y/uploads/D/shard-0/chunk-0.tar.zst", "p/sub/uploads/C/manifest.json.gz"), nil)
	stored := func() *manifest.StoredUploads { return manifest.NewStoredUploads(srv.Client(), "b") }

	refusal, err := refuseBalanceForeign(ctx, stored(), "b", "p", manifest3010(), src)
	require.NoError(t, err)
	assert.NoError(t, refusal, "an upload whose chunks are in its own root")

	refusal, err = refuseBalanceForeign(ctx, stored(), "b", "p",
		manifest3010("uploads/A/y/uploads/D/shard-0/chunk-0.tar.zst"), src)
	require.NoError(t, err)
	assert.NoError(t, refusal, "a nested root with no manifest is the deletes' look's")

	refusal, err = refuseBalanceForeign(ctx, stored(), "b", "p", manifest3010("p/sub/uploads/C/shard-0/chunk-0.tar.zst",
		"q/x.bin", "uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst"), src)
	require.NoError(t, err)
	require.Error(t, refusal)
	msg := refusal.Error()
	for _, want := range []string{
		"refusing to balance upload A, so nothing was read or written: its manifest names 3 chunk(s)",
		"s3://b/p/uploads/A/,",
		"- s3://b/p/sub/uploads/C/shard-0/chunk-0.tar.zst: outside this upload's root, in the upload root " +
			"s3://b/p/sub/uploads/C/, which may be that of the dataset at s3://b/p/sub\n",
		"- s3://b/p/q/x.bin: outside this upload's root, in no upload root",
		"- s3://b/p/uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst: in s3://b/p/uploads/A/x/uploads/B/, the root of " +
			"another upload, whose manifest is stored there",
		"aws s3api head-object --bucket b --key p/uploads/A/manifest.json.gz",
		"cargoship list s3://b/p/sub lists",
		"cargoship list s3://b/p/uploads/A/x lists",
		"What to do: don't balance this upload",
		balanceContainedIssue,
	} {
		assert.Contains(t, msg, want)
	}
	assert.Less(t, strings.Index(msg, "To tell whether the manifest is genuine"), strings.Index(msg, "What to do"),
		"how to tell the manifest is genuine comes first")

	_, err = refuseBalanceForeign(ctx, manifest.NewStoredUploads(failingLister3010{errors.New("AccessDenied")}, "b"),
		"b", "p", manifest3010(), src)
	assert.ErrorContains(t, err, "AccessDenied")
	assert.ErrorContains(t, err, "s3://b/p/uploads/A/shard-0/chunk-0.tar.zst")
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

// TestKeepNestedVacated pins #3010's look before the deletes: a vacated
// chunk in, or beside, an upload root nested in the upload's own that holds
// what CargoShip writes in one is kept, and said; the upload's own are
// deleted; and a listing that fails keeps them all.
func TestKeepNestedVacated(t *testing.T) {
	ctx := context.Background()
	own := uploadRoots("p", "A")
	nested := "p/uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst"
	beside := "p/uploads/A/x/b.dat"
	mine := "p/uploads/A/shard-0/chunk-0.tar.zst"
	srv := s3listtest.NewServer(t, s3listtest.Keys("p/uploads/A/manifest.json.gz", mine, nested, beside), nil)

	rest, kept, touched, err := keepNestedVacated(ctx, srv.Client(), "b", "p", own, []string{mine, nested, beside})
	require.NoError(t, err)
	assert.Equal(t, []string{mine}, rest)
	assert.Equal(t, []string{nested, beside}, kept)
	require.Len(t, touched.roots, 1)
	assert.Equal(t, "p/uploads/A/x/uploads/B/", touched.roots[0].root)

	rest, kept, _, err = keepNestedVacated(ctx, srv.Client(), "b", "p", own, []string{mine})
	require.NoError(t, err)
	assert.Equal(t, []string{mine}, rest)
	assert.Empty(t, kept)

	var w bytes.Buffer
	assert.Equal(t, []string{mine}, keepNestedOrSay(ctx, &w, srv.Client(), "b", "p", own, []string{mine, nested}))
	out := w.String()
	for _, want := range []string{
		"Warning: left 1 vacated chunk(s) in place, which may be another upload's",
		"- s3://b/p/uploads/A/x/uploads/B/, which holds shard-0/chunk-0.tar.zst",
		"- s3://b/" + nested,
		"aws s3 ls --recursive s3://b/p/uploads/A/x/uploads/B/",
		"Only once you are sure none is may you remove them by hand",
	} {
		assert.Contains(t, out, want)
	}
	assert.Less(t, strings.Index(out, "Check each root"), strings.Index(out, "remove them by hand"))

	w.Reset()
	assert.Nil(t, keepNestedOrSay(ctx, &w, failingLister3010{errors.New("AccessDenied")}, "b", "p", own,
		[]string{mine}), "a listing that fails keeps them all")
	assert.Contains(t, w.String(), "so each is left in place: ")
	assert.Contains(t, w.String(), "AccessDenied")

	rest, kept, _, err = keepNestedVacated(ctx, failingLister3010{errors.New("x")}, "b", "p", own, nil)
	require.NoError(t, err, "nothing to delete lists nothing")
	assert.Empty(t, rest)
	assert.Empty(t, kept)
}
