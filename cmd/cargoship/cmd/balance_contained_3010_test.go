package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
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

// swapLister3010 lists with c, which a test can swap for another, as what
// S3 holds changes.
type swapLister3010 struct{ c *s3.Client }

func (l *swapLister3010) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input,
	opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	return l.c.ListObjectsV2(ctx, in, opts...)
}

func (l *swapLister3010) ListMultipartUploads(ctx context.Context, in *s3.ListMultipartUploadsInput,
	opts ...func(*s3.Options)) (*s3.ListMultipartUploadsOutput, error) {
	return l.c.ListMultipartUploads(ctx, in, opts...)
}

// allowed3010 returns the prefixes, as keys in bucket b, that msg, a
// refusal of a listing that failed, says to allow s3:ListBucket on, and
// whether it says to allow s3:ListBucketMultipartUploads.
func allowed3010(t *testing.T, msg string) (prefixes []string, multiparts bool) {
	t.Helper()
	m := regexp.MustCompile(`Allow s3:ListBucket on the prefixes? (.+?), and those under (?:them|it)`).FindStringSubmatch(msg)
	require.NotNil(t, m, "the refusal says what to allow:\n%s", msg)
	for _, p := range strings.Split(strings.ReplaceAll(m[1], " and ", ", "), ", ") {
		k, ok := strings.CutPrefix(p, "s3://b/")
		require.True(t, ok, "%q is a prefix in the bucket", p)
		prefixes = append(prefixes, k)
	}
	return prefixes, strings.Contains(msg, "s3:ListBucketMultipartUploads on the bucket")
}

// priorKeys3010 is upload A's manifest under the prefix "uploads", its one
// chunk one a balance made before #1637, whose key before #1637 is the key
// it records, in the bucket root's uploads/A/, and that key.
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
//
// Round 3, 3: only when S3 doesn't hold it at its key. One it holds there
// is read there, and the other key isn't, so what that key's root holds is
// no reason to refuse: round 2 refused the balance of a genuine upload whose
// copy at the bucket root holds a manifest, which v0.56.0 ran.
func TestRefuseBalanceForeign_PriorKeys(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	cs := balanceReadKeys(m)
	require.Len(t, cs, 1)
	require.Contains(t, cs[0].at, chunk, "its key before #1637 is the key it records")
	own := "uploads/" + chunk
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}

	srv := s3listtest.NewServer(t, s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk), nil)
	assert.NoError(t, refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src),
		"a root there that holds no manifest")

	srv = s3listtest.NewServer(t, s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk,
		"uploads/A/manifest.json.gz"), nil)
	err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "- s3://b/"+own+", which a balance may "+
		"read at s3://b/"+chunk+": that is in s3://b/uploads/A/, the root of another upload, whose manifest is stored there")
	assert.Contains(t, err.Error(), "\n  cargoship list s3://b/uploads/A\n")

	srv = s3listtest.NewServer(t, s3listtest.Keys("uploads/uploads/A/manifest.json.gz", own, chunk,
		"uploads/A/manifest.json.gz"), nil)
	assert.NoError(t, refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src),
		"a chunk S3 holds at its key, which a balance reads there, whatever its other keys' roots hold")
}

// headObject3010 is how the refusal names an object at key, in the bucket b,
// with the command that checks it.
func headObject3010(key string) string {
	return "\n  - s3://b/" + key + ": aws s3api head-object --bucket b --key " + key + "\n"
}

// multipart3010 is how the refusal names the multipart upload id at key, in
// the bucket b, with the command that checks it.
func multipart3010(key, id string) string {
	return "\n  - a multipart upload at s3://b/" + key + ", upload ID " + id +
		": aws s3api list-multipart-uploads --bucket b --prefix " + key + "\n"
}

// requireNoRemoval3010 fails unless msg gives no command that removes
// anything: whether to remove one is the user's call (the #3010 review,
// round 6).
func requireNoRemoval3010(t *testing.T, msg string) {
	t.Helper()
	for _, rm := range []string{"aws s3 rm", "abort-multipart-upload", "--recursive s3://b/uploads/A/shard-", "rm -r"} {
		assert.NotContains(t, msg, rm, "no command that removes anything")
	}
}

// requireKept3010 fails unless msg names each of keys, the keys under the
// root a balance may read this manifest's chunks at, as keys to keep, after
// what it names that refuses the balance, and not as one of those.
func requireKept3010(t *testing.T, msg string, keys ...string) {
	t.Helper()
	const keep = "Keep these: this upload reads them"
	require.Contains(t, msg, keep)
	for _, k := range keys {
		assert.Contains(t, msg, "\n  - s3://b/"+k+"\n", "each key to keep is named")
		assert.Less(t, strings.Index(msg, keep), strings.Index(msg, "\n  - s3://b/"+k+"\n"), "under the keep heading")
		assert.NotContains(t, msg, headObject3010(k), "not as one that refuses the balance")
	}
}

// TestRefuseBalanceForeign_CounterpartRoot pins the #3010 review, round 3,
// 4: the bucket root's uploads/A/, where a balance reads a chunk of
// uploads/uploads/A/ at its key before #1637, is no root nested in the
// upload's own, so the look for a nested upload didn't look at what it
// holds itself. An upload still storing its first chunks there, which has
// stored no manifest yet, refuses the balance as one in a nested root does:
// a chunk of its, a file of its files/, or a multipart upload. The chunks
// the manifest names, which the balance reads there, and an object no
// CargoShip run writes, don't.
//
// Round 4, 1, and round 5, 1: a chunk under shard-N/, or a multipart upload
// of one, may be the upload's own leftover, which can't be told from
// another upload's under the same ID; a file under files/ or a manifest,
// which no balance writes, is another upload's, and refuses it outright.
//
// Round 6: the refusal gives no command that removes anything, only one
// that checks each it names, with its exact key, what refuses it first. A
// multipart upload counts as an object at its key does: one at a key no
// run writes, as a stray tmp.bin, or under a subtree, refuses nothing. And
// the keys under the root this manifest's chunks are read at are named as
// keys to keep, so a listing of the root can't be misread.
func TestRefuseBalanceForeign_CounterpartRoot(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	stored := s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk)
	const orphan, mpu = "uploads/A/shard-1/chunk-rebalance-7.tar.zst", "uploads/A/shard-2/chunk-rebalance-8.tar.zst"
	const file, big = "uploads/A/files/a.txt", "uploads/A/files/big.bin"
	for _, tc := range []struct {
		name    string
		objects []string
		uploads []s3listtest.Upload
		named   []string // each line the refusal names, in order
		another bool     // what is named is another upload's
	}{
		{name: "a chunk", objects: []string{orphan}, named: []string{headObject3010(orphan)}},
		{name: "a multipart upload", uploads: []s3listtest.Upload{{Key: mpu, UploadID: "mpu-8"}},
			named: []string{multipart3010(mpu, "mpu-8")}},
		{name: "a chunk and a multipart upload", objects: []string{orphan},
			uploads: []s3listtest.Upload{{Key: mpu, UploadID: "mpu-8"}},
			named:   []string{headObject3010(orphan), multipart3010(mpu, "mpu-8")}},
		{name: "a file", objects: []string{file}, named: []string{headObject3010(file)}, another: true},
		{name: "a manifest", objects: []string{"uploads/A/manifest.tmp"},
			named: []string{headObject3010("uploads/A/manifest.tmp")}, another: true},
		{name: "a multipart upload of a file", uploads: []s3listtest.Upload{{Key: big, UploadID: "mpu-9"}},
			named: []string{multipart3010(big, "mpu-9")}, another: true},
		{name: "each of them", objects: []string{orphan, file},
			uploads: []s3listtest.Upload{{Key: mpu, UploadID: "mpu-8"}, {Key: big, UploadID: "mpu-9"}},
			named: []string{headObject3010(file), multipart3010(big, "mpu-9"), headObject3010(orphan),
				multipart3010(mpu, "mpu-8")}, another: true},
		{name: "an object no run writes", objects: []string{"uploads/A/notes.txt"}},
		{name: "a multipart upload at a key no run writes",
			uploads: []s3listtest.Upload{{Key: "uploads/A/tmp.bin", UploadID: "mpu-t"}}},
		{name: "a multipart upload under a subtree",
			uploads: []s3listtest.Upload{{Key: "uploads/A/x/shard-0/chunk-0.tar.zst", UploadID: "mpu-x"}}},
		{name: "nothing else"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := s3listtest.NewServer(t, append(slices.Clone(stored), s3listtest.Keys(tc.objects...)...), tc.uploads)
			err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
			if len(tc.named) == 0 {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			msg := err.Error()
			t.Log(msg)
			assert.Contains(t, msg, "refusing to balance upload A, so nothing was read or written")
			assert.Contains(t, msg, "- s3://b/uploads/"+chunk+", which a balance may read at s3://b/"+chunk+": that is in "+
				"s3://b/uploads/A/, an upload root outside this upload's own that holds what CargoShip writes in one, "+
				"besides the chunks this manifest names")
			at := 0
			for _, n := range tc.named {
				i := strings.Index(msg, n)
				require.GreaterOrEqual(t, i, 0, "each is named, with the command that checks it: %q", n)
				assert.Greater(t, i, at, "in order, what refuses it first: %q", n)
				at = i
			}
			requireNoRemoval3010(t, msg)
			requireKept3010(t, msg, chunk)
			if tc.another {
				assert.Contains(t, msg, "is another upload's, stored under this upload's ID")
				assert.NotContains(t, msg, "leftover")
				assert.NotContains(t, msg, "unless")
				assert.Contains(t, msg, "What to do: don't balance this upload")
				return
			}
			assert.Contains(t, msg, "may be this upload's own leftovers, or another upload's under this upload's ID: "+
				"CargoShip can't tell which")
			assert.Contains(t, msg, "your call")
			assert.Contains(t, msg, "What to do: unless you confirm that each chunk and multipart upload said above")

			// Once they are gone, the balance runs.
			srv = s3listtest.NewServer(t, slices.Clone(stored), nil)
			assert.NoError(t, refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src))
		})
	}
}

// priorKeysN3010 is priorKeys3010 with n chunks, each at its key before
// #1637, and those keys.
func priorKeysN3010(n int) (*manifest.Manifest, []string) {
	m, _ := priorKeys3010()
	m.Chunks, m.Files = nil, nil
	var keys []string
	for i := range n {
		k := fmt.Sprintf("uploads/A/shard-0/chunk-rebalance-%02d.tar.zst", i)
		keys = append(keys, k)
		m.Chunks = append(m.Chunks, manifest.ChunkEntry{ID: i, S3Key: k})
		m.Files = append(m.Files, manifest.FileEntry{Path: fmt.Sprintf("f%02d.dat", i), Size: 1, ChunkID: i, S3Key: k})
	}
	m.TotalChunks, m.TotalFiles = n, int64(n)
	return m, keys
}

// TestCounterpartMark_NamesTen pins the #3010 review, round 5, 2, and round
// 6: what a counterpart root holds is named up to ten, with how many it
// holds and the command that checks each named, what refuses the balance
// first, so a multipart upload under files/ isn't lost behind thousands of
// chunks; the keys to keep are named up to ten too; and a root of thousands
// gives a refusal of tens of lines, with no command that removes anything.
func TestCounterpartMark_NamesTen(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	var keys []string
	for i := range 3000 {
		keys = append(keys, fmt.Sprintf("uploads/A/shard-1/chunk-rebalance-%04d.tar.zst", i))
	}
	objects := append(s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk), s3listtest.Keys(keys...)...)
	var uploads []s3listtest.Upload
	for i := range 3 {
		uploads = append(uploads, s3listtest.Upload{Key: fmt.Sprintf("uploads/A/shard-2/chunk-rebalance-%d.tar.zst", i),
			UploadID: fmt.Sprintf("mpu-%d", i)})
	}

	t.Run("leftovers", func(t *testing.T) {
		srv := s3listtest.NewServer(t, objects, uploads)
		err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
		require.Error(t, err)
		msg := err.Error()
		t.Log(msg)
		assert.Less(t, strings.Count(msg, "\n"), 60, "a refusal of tens of lines")
		assert.Contains(t, msg, "3000 chunk(s) and 3 multipart upload(s)")
		assert.Contains(t, msg, headObject3010(keys[9]))
		assert.NotContains(t, msg, keys[10], "the first ten are named")
		assert.Equal(t, 10, strings.Count(msg, ": aws s3api head-object --bucket b --key uploads/A/shard-1/"))
		assert.Contains(t, msg, "\n  ... and 2993 more\n")
		assert.Contains(t, msg, "names the next")
		requireNoRemoval3010(t, msg)
	})

	t.Run("another upload's, what refuses it first", func(t *testing.T) {
		const big = "uploads/A/files/big.bin"
		srv := s3listtest.NewServer(t, objects, append(slices.Clone(uploads), s3listtest.Upload{Key: big, UploadID: "mpu-f"}))
		err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
		require.Error(t, err)
		msg := err.Error()
		t.Log(msg)
		assert.Less(t, strings.Count(msg, "\n"), 60, "a refusal of tens of lines")
		assert.Contains(t, msg, "is another upload's, stored under this upload's ID")
		require.Contains(t, msg, multipart3010(big, "mpu-f"), "the multipart upload that refuses it is named")
		assert.Less(t, strings.Index(msg, multipart3010(big, "mpu-f")), strings.Index(msg, headObject3010(keys[0])),
			"before the chunks")
		assert.NotContains(t, msg, keys[9], "it takes one of the ten")
		assert.Contains(t, msg, "\n  ... and 2994 more\n")
		requireNoRemoval3010(t, msg)
	})

	t.Run("the keys to keep", func(t *testing.T) {
		m, reads := priorKeysN3010(12)
		const orphan = "uploads/A/shard-1/chunk-rebalance-7777.tar.zst"
		srv := s3listtest.NewServer(t, s3listtest.Keys(append([]string{"uploads/uploads/A/manifest.json.gz", orphan},
			reads...)...), nil)
		err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
		require.Error(t, err)
		msg := err.Error()
		t.Log(msg)
		requireKept3010(t, msg, reads[:10]...)
		assert.NotContains(t, msg, "\n  - s3://b/"+reads[10]+"\n", "the first ten are named")
		assert.Greater(t, strings.LastIndex(msg, "\n  ... and 2 more\n"), strings.Index(msg, "Keep these"),
			"and how many more")
		assert.Contains(t, msg, headObject3010(orphan))
	})
}

// TestRefuseBalanceForeign_AMultipartUploadAtAKeyItReads pins the #3010
// review, round 7, 2: a multipart upload open at the key a balance reads a
// chunk at, in the bucket root's uploads/A/, was named as a possible
// leftover while the object at that key was named to keep. A balance writes
// only new chunk-rebalance-M keys, never one the manifest names, so it is
// another upload's: the refusal is outright, with no "unless".
func TestRefuseBalanceForeign_AMultipartUploadAtAKeyItReads(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	srv := s3listtest.NewServer(t, s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk),
		[]s3listtest.Upload{{Key: chunk, UploadID: "mpu-r"}})
	err := refuseBalanceForeign(ctx, srv.Client(), "b", "uploads", m, src)
	require.Error(t, err)
	msg := err.Error()
	t.Log(msg)
	assert.Contains(t, msg, "is another upload's, stored under this upload's ID")
	assert.Contains(t, msg, multipart3010(chunk, "mpu-r"))
	requireKept3010(t, msg, chunk)
	assert.NotContains(t, msg, "leftover")
	assert.NotContains(t, msg, "unless")
	requireNoRemoval3010(t, msg)
}

// TestCounterpartMark_ListsShareNoKey pins the #3010 review, round 7, over
// each layout of a counterpart root's objects and multipart uploads, with
// keys a balance reads chunks at, under shard-N/, under files/ and at a
// partial manifest:
//
//   - 1: a key the manifest's chunks are read at under files/, or at a
//     manifest, is another upload's, read or not: no CargoShip chunk is
//     stored there, so the manifest that reads one there isn't one
//     CargoShip wrote. Round 6 named it to keep, and it marked nothing.
//   - 2: no key is named both as a possible leftover and to keep; a
//     multipart upload at a key the manifest reads is another upload's.
func TestCounterpartMark_ListsShareNoKey(t *testing.T) {
	ctx := context.Background()
	m, _ := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	const root = "uploads/A/"
	const (
		readChunk = root + "shard-0/chunk-rebalance-0.tar.zst"
		readFile  = root + "files/x.dat"
		readMan   = root + "manifest.partial.json"
		orphan    = root + "shard-1/chunk-rebalance-7.tar.zst"
		open      = root + "shard-2/chunk-rebalance-8.tar.zst"
	)
	reads := []string{readChunk, readFile, readMan}
	objects := []string{readChunk, readFile, readMan, orphan}
	uploads := []string{readChunk, open, readFile}
	n := len(objects) + len(uploads)
	for set := range 1 << n {
		var objs []string
		var ups []s3listtest.Upload
		for i, k := range objects {
			if set&(1<<i) != 0 {
				objs = append(objs, k)
			}
		}
		for i, k := range uploads {
			if set&(1<<(len(objects)+i)) != 0 {
				ups = append(ups, s3listtest.Upload{Key: k, UploadID: fmt.Sprintf("mpu-%d", i)})
			}
		}
		srv := s3listtest.NewServer(t, s3listtest.Keys(objs...), ups)
		r := newChunkReadCheck(srv.Client(), "b", "uploads", m, src)
		for _, k := range reads {
			r.readable[k] = true
		}
		require.NoError(t, r.list(ctx, []string{root}))
		require.NoError(t, r.mark(ctx, []string{root}))
		c := r.marks[root]
		layout := fmt.Sprintf("objects %q, multipart uploads %q", objs, ups)
		readOther := slices.Contains(objs, readFile) || slices.Contains(objs, readMan)
		uploadRead := slices.ContainsFunc(ups, func(u s3listtest.Upload) bool { return slices.Contains(reads, u.Key) })
		if readOther || uploadRead {
			require.NotNil(t, c, "refused: %s", layout)
			assert.True(t, c.another(), "outright, as another upload's: %s", layout)
		}
		if c == nil {
			continue
		}
		leftovers := slices.Clone(c.chunks)
		for _, u := range c.multiparts {
			leftovers = append(leftovers, u.key)
		}
		for _, k := range leftovers {
			assert.NotContains(t, c.reads, k, "named both as a possible leftover and to keep: %s", layout)
			assert.NotContains(t, reads, k, "a key it reads, named as a possible leftover: %s", layout)
		}
		for _, k := range c.reads {
			assert.Equal(t, readChunk, k, "only a key under shard-N/ is named to keep: %s", layout)
		}
	}
}

// TestRefuseBalanceForeign_NamesWhatItLists pins the #3010 review, round 3,
// 2: the refusal of a listing that failed names the prefixes the check
// lists, so a role allowed s3:ListBucket on exactly those, and those under
// them, gets past it. Round 2 named the upload's roots and the counterpart
// root, not the roots StoredUploads.Holding lists for a key a chunk may be
// read at, such as the bucket root's /uploads/A/.
func TestRefuseBalanceForeign_NamesWhatItLists(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	srv := s3listtest.NewServer(t, s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk), nil)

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

// TestBalanceForeignRefusal_ListsTen: the refusal names the first ten.
func TestBalanceForeignRefusal_ListsTen(t *testing.T) {
	var found []balanceForeignKey
	for i := range 12 {
		found = append(found, balanceForeignKey{key: "q/" + string(rune('a'+i))})
	}
	msg := balanceForeignRefusal("b", "A", "p/uploads/A/", "p/uploads/A/manifest.json.gz", found, false).Error()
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

// TestChunkReadCheck_ReadElsewhere pins the #3010 review, round 3, 3: a key
// S3 gives a chunk at other than its own is checked there before anything
// is written, and refused as the check before the plan refuses one, saying
// nothing was written; even one the check before the plan asked about, which
// is listed afresh (round 4, 2); and one whose listing fails refuses, naming
// what to allow.
func TestChunkReadCheck_ReadElsewhere(t *testing.T) {
	ctx := context.Background()
	m, chunk := priorKeys3010()
	own := "uploads/" + chunk
	src := manifest.ManifestSource{Key: "uploads/uploads/A/manifest.json.gz"}
	srv := s3listtest.NewServer(t, s3listtest.Keys("uploads/uploads/A/manifest.json.gz", own, chunk,
		"uploads/A/manifest.json.gz"), nil)

	r := newChunkReadCheck(srv.Client(), "b", "uploads", m, src)
	require.NoError(t, r.refuse(ctx), "S3 lists the chunk at its key")
	err := r.readElsewhere(ctx, own, chunk)
	require.Error(t, err, "and gives it at its key before #1637, in the root of another upload")
	msg := err.Error()
	assert.Contains(t, msg, "refusing to balance upload A, so nothing was written: S3 gave 1 chunk(s)")
	assert.Contains(t, msg, "- s3://b/"+own+", which a balance may read at s3://b/"+chunk+": that is in s3://b/uploads/A/, "+
		"the root of another upload, whose manifest is stored there")
	assert.Contains(t, msg, "If aws s3api head-object --bucket b --key "+own+" finds the chunk at its own key now")

	// Round 4, 2: a key the check before the plan asked about is asked
	// about again, listed afresh, as what was stored there since is unseen
	// otherwise: a chunk an upload began storing in the root, or its
	// manifest.
	clean := s3listtest.Keys("uploads/uploads/A/manifest.json.gz", chunk)
	for _, tc := range []struct {
		name, added, says string
	}{
		{"nothing since", "", ""},
		{"a chunk since", "uploads/A/shard-1/chunk-0.tar.zst", headObject3010("uploads/A/shard-1/chunk-0.tar.zst")},
		{"a manifest since", "uploads/A/manifest.json.gz", "the root of another upload, whose manifest is stored there"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &swapLister3010{c: s3listtest.NewServer(t, clean, nil).Client()}
			r := newChunkReadCheck(l, "b", "uploads", m, src)
			require.NoError(t, r.refuse(ctx), "the chunk is gone from its key, and nothing else is where it is read")
			objects := slices.Clone(clean)
			if tc.added != "" {
				objects = append(objects, s3listtest.Keys(tc.added)...)
			}
			l.c = s3listtest.NewServer(t, objects, nil).Client()
			err := r.readElsewhere(ctx, own, chunk)
			if tc.says == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "refusing to balance upload A, so nothing was written")
			assert.Contains(t, err.Error(), tc.says)
		})
	}

	r = newChunkReadCheck(failingLister3010{errors.New("AccessDenied")}, "b", "uploads", m, src)
	err = r.readElsewhere(ctx, own, chunk)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to balance upload A, so nothing was written: unable to tell")
	assert.Contains(t, err.Error(), "Allow s3:ListBucket on the prefixes s3://b/uploads/A/ and s3://b//uploads/A/, "+
		"and those under them, and s3:ListBucketMultipartUploads on the bucket")
}
