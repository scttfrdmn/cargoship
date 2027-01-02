package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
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

func (l failingLister3010) ListMultipartUploads(context.Context, *s3.ListMultipartUploadsInput,
	...func(*s3.Options)) (*s3.ListMultipartUploadsOutput, error) {
	return nil, l.err
}

// scopedLister3010 answers from srv each listing of objects whose prefix is
// under one of allow, and each of multipart uploads when multiparts is set,
// and refuses every other AccessDenied, as S3 refuses a role whose
// s3:ListBucket is scoped to allow by the s3:prefix condition key, and
// which s3:ListBucketMultipartUploads is granted to, or not. asked gets
// each prefix of objects it was asked to list.
type scopedLister3010 struct {
	srv        *s3.Client
	allow      []string
	multiparts bool
	asked      *[]string
}

func (l scopedLister3010) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input,
	opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	p := aws.ToString(in.Prefix)
	if l.asked != nil {
		*l.asked = append(*l.asked, p)
	}
	if !underAnyRoot(p, l.allow) {
		return nil, fmt.Errorf("AccessDenied: s3:ListBucket on the prefix %q", p)
	}
	return l.srv.ListObjectsV2(ctx, in, opts...)
}

func (l scopedLister3010) ListMultipartUploads(ctx context.Context, in *s3.ListMultipartUploadsInput,
	opts ...func(*s3.Options)) (*s3.ListMultipartUploadsOutput, error) {
	if !l.multiparts {
		return nil, fmt.Errorf("AccessDenied: s3:ListBucketMultipartUploads (the prefix %q)", aws.ToString(in.Prefix))
	}
	return l.srv.ListMultipartUploads(ctx, in, opts...)
}

// allowed3010 returns the prefixes, as keys in bucket b, that msg, a
// refusal of a listing that failed, says to allow s3:ListBucket on, and
// whether it says to allow s3:ListBucketMultipartUploads.
func allowed3010(t *testing.T, msg string) (prefixes []string, multiparts bool) {
	t.Helper()
	m := regexp.MustCompile(`Allow s3:ListBucket on the prefix(?:es)? (.+?), and those under (?:them|it)`).FindStringSubmatch(msg)
	require.NotNil(t, m, "the refusal says what to allow:\n%s", msg)
	for _, p := range strings.Split(strings.ReplaceAll(m[1], " and ", ", "), ", ") {
		k, ok := strings.CutPrefix(p, "s3://b/")
		require.True(t, ok, "%q is a prefix in the bucket", p)
		prefixes = append(prefixes, k)
	}
	return prefixes, strings.Contains(msg, "s3:ListBucketMultipartUploads on the bucket")
}

// priorKeys3010 is upload A's manifest under the prefix "uploads", its one
// chunk one a balance made, recorded relative to the prefix, and that key.
func priorKeys3010() (*manifest.Manifest, string) {
	const chunk = "uploads/A/shard-0/chunk-rebalance-0.tar.zst"
	return &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Prefix: "uploads", Bucket: "b",
		ShardCount: 2, Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: chunk}},
		Files:  []manifest.FileEntry{{Path: "a.dat", Size: 1, S3Key: chunk}}, TotalChunks: 1, TotalFiles: 1}, chunk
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
// upload under the prefix. A key that names no upload there is none, in a
// manifest wholly its upload's too (#3168). Another upload's chunk, which a
// balance leaves where it is (#2659), and a direct upload's files, which no
// chunk holds, are none.
func TestBalanceTakenKeys(t *testing.T) {
	m := manifest3010("p/sub/uploads/C/shard-0/chunk-0.tar.zst", "uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst")
	assert.Equal(t, []string{"p/uploads/A/shard-0/chunk-0.tar.zst",
		"p/uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst"}, balanceTakenKeys(m),
		"a key that names no upload under the prefix is none")

	other := manifest3010("uploads/B/shard-0/chunk-0.tar.zst")
	assert.Equal(t, []string{"p/uploads/A/shard-0/chunk-0.tar.zst"}, balanceTakenKeys(other),
		"another upload's chunk under the prefix is none")

	direct := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Prefix: "p",
		Files: []manifest.FileEntry{{Path: "a.txt", Size: 1, S3Key: "p/a.txt"}}}
	assert.Empty(t, balanceTakenKeys(direct), "a direct upload's files")
}

// TestRefuseBalanceForeign pins #3010's check before a balance plans: a
// chunk the manifest takes as its upload's own in a nested upload root that
// holds that upload's manifest, or in, or beside, one that holds only its
// chunks (the #3010 review, round 2, 2), refuses it, named, with commands
// that run as given (round 2, 1); and a listing that fails refuses it,
// saying what to allow (round 2, 5). A chunk whose key names no upload
// under the prefix, which a balance doesn't take (#3168), is none.
func TestRefuseBalanceForeign(t *testing.T) {
	ctx := context.Background()
	src := manifest.ManifestSource{Key: "p/uploads/A/manifest.json.gz"}
	srv := s3listtest.NewServer(t, s3listtest.Keys("p/uploads/A/manifest.json.gz", "p/uploads/A/shard-0/chunk-0.tar.zst",
		"p/uploads/A/x/uploads/B/manifest.json.gz", "p/uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst",
		"p/uploads/A/y/uploads/D/shard-0/chunk-0.tar.zst", "p/sub/uploads/C/manifest.json.gz"), nil)

	assert.NoError(t, refuseBalanceForeign(ctx, srv.Client(), "b", "p", manifest3010(), src),
		"an upload whose chunks are in its own root")

	refusal := refuseBalanceForeign(ctx, srv.Client(), "b", "p", manifest3010("p/sub/uploads/C/shard-0/chunk-0.tar.zst",
		"q/x.bin", "uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst", "uploads/A/y/uploads/D/shard-0/chunk-0.tar.zst"),
		src)
	require.Error(t, refusal)
	msg := refusal.Error()
	for _, want := range []string{
		"refusing to balance upload A, so nothing was read or written: its manifest names 2 chunk(s)",
		"s3://b/p/uploads/A/,",
		"- s3://b/p/uploads/A/x/uploads/B/shard-0/chunk-0.tar.zst: that is in s3://b/p/uploads/A/x/uploads/B/, the " +
			"root of another upload, whose manifest is stored there",
		"- s3://b/p/uploads/A/y/uploads/D/shard-0/chunk-0.tar.zst: that is in, or beside, " +
			"s3://b/p/uploads/A/y/uploads/D/, an upload root inside this upload's own that holds shard-0/chunk-0.tar.zst",
		"aws s3api head-object --bucket b --key p/uploads/A/manifest.json.gz",
		"\n  cargoship list s3://b/p/uploads/A/x/uploads/B\n",
		"\n  cargoship list s3://b/p/uploads/A/y/uploads/D\n",
		"aws s3 ls --recursive s3://b/p/uploads/A/y/uploads/D/",
		"aws s3api list-multipart-uploads --bucket b --prefix p/uploads/A/y/uploads/D/",
		"What to do: don't balance this upload",
		"aws s3api list-object-versions --bucket b --prefix p/uploads/A/manifest.json.gz lists those",
		balanceContainedIssue,
	} {
		assert.Contains(t, msg, want)
	}
	assert.NotContains(t, msg, "s3://b/p/sub/", "a chunk a balance doesn't take is none")
	assert.NotContains(t, msg, "x.bin", "a chunk a balance doesn't take is none")
	assert.Less(t, strings.Index(msg, "To tell whether the manifest is genuine"), strings.Index(msg, "What to do"),
		"how to tell the manifest is genuine comes first")

	err := refuseBalanceForeign(ctx, failingLister3010{errors.New("AccessDenied")}, "b", "p", manifest3010(), src)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to balance upload A, so nothing was read or written: unable to tell")
	assert.Contains(t, err.Error(), "AccessDenied")
	assert.Contains(t, err.Error(), "Allow s3:ListBucket on the prefix s3://b/p/uploads/A/, "+
		"and those under it, and run the balance again, as a dry run first")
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

	// Round 3, 1: the deletes run once the rebalanced manifest is stored,
	// which names none of them, so no balance after deletes them: the
	// warning doesn't say one would, and says how to check each and remove
	// it by hand, naming each, every one, as nothing else names them.
	w.Reset()
	var many []string
	for i := range 12 {
		many = append(many, fmt.Sprintf("p/uploads/A/shard-0/chunk-%d.tar.zst", i))
	}
	assert.Nil(t, keepVacatedOrSay(ctx, &w, failingLister3010{errors.New("AccessDenied")}, "b", "p", own,
		append(many, prior)), "a listing that fails keeps them all")
	out = w.String()
	t.Log(out)
	for _, want := range []string{
		"Warning: unable to look for an upload stored inside this upload's root",
		"so each is left in place: ",
		"AccessDenied",
		"The rebalanced manifest no longer names them, so no balance after this one deletes them",
		"aws s3api head-object --bucket b --key " + many[0],
		"\n  aws s3 ls --recursive s3://b/p/uploads/A/\n",
		"\n  aws s3 ls --recursive s3://b/uploads/A/\n",
		"remove each by hand",
		"- s3://b/" + many[11] + "\n",
		"- s3://b/" + prior,
	} {
		assert.Contains(t, out, want)
	}
	assert.NotContains(t, out, "run the balance again", "a balance after this one never sees them")
	assert.NotContains(t, out, "\n  ... and ", "each is named")
	assert.Less(t, strings.Index(out, "head-object"), strings.Index(out, "remove each by hand"))

	rest, outside, kept, _, err = keepVacated(ctx, failingLister3010{errors.New("x")}, "b", "p", own, nil)
	require.NoError(t, err, "nothing to delete lists nothing")
	assert.Empty(t, rest)
	assert.Empty(t, outside)
	assert.Empty(t, kept)
}

// TestRefuseBalanceForeign_NamesWhatItLists pins the #3010 review, round 3,
// 2: the refusal of a listing that failed names the prefixes the check
// lists, so a role allowed s3:ListBucket on exactly those, and those under
// them, gets past it.
func TestRefuseBalanceForeign_NamesWhatItLists(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	srv := s3listtest.NewServer(t, s3listtest.Keys("uploads/uploads/A/manifest.json.gz", "uploads/"+chunk), nil)

	var asked []string
	err := refuseBalanceForeign(ctx, scopedLister3010{srv: srv.Client(), asked: &asked}, "b", "uploads", m, src)
	require.Error(t, err, "nothing is allowed")
	allow, multiparts := allowed3010(t, err.Error())
	t.Log(err)

	asked = nil
	err = refuseBalanceForeign(ctx, scopedLister3010{srv: srv.Client(), allow: allow, multiparts: multiparts,
		asked: &asked}, "b", "uploads", m, src)
	assert.NoError(t, err, "allowed what the refusal named, %q, it listed %q", allow, asked)
}
