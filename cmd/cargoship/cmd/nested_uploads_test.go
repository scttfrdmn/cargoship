package cmd

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/s3list/s3listtest"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestNestedUploadMarker pins what marks an upload root (#2877): a
// manifest-named object directly in it, its backups and partial manifests
// too, and a chunk under a shard- directory. A direct upload's files, under
// files/, and objects of other names mark nothing.
func TestNestedUploadMarker(t *testing.T) {
	for rel, want := range map[string]bool{
		"manifest.json.gz":                     true,
		"manifest.json":                        true,
		"manifest.encrypted.json.gz":           true,
		"manifest.partial.json.gz":             true,
		"manifest.json.gz.pre-compact.bak":     true,
		"manifest.json.bak":                    true,
		"shard-0/chunk-0.tar.zst":              true,
		"shard-3/chunk-rebalance-1.tar.zst":    true,
		"manifest":                             false,
		"notes.txt":                            false,
		"files/manifest.json":                  false,
		"files/shard-0/chunk-0.tar.zst":        false,
		"sub/manifest.json.gz":                 false,
		"shard-0":                              false,
		"manifestation.json":                   false,
		"files/site/uploads/pwa/manifest.json": false,
	} {
		assert.Equal(t, want, nestedUploadMarker(rel), rel)
	}
}

// TestNestedUploads_RootsOf pins which upload roots a key is in, below a
// command's own: each uploads/<id>/ segment past the own root, outermost
// first, with more of the key after it.
func TestNestedUploads_RootsOf(t *testing.T) {
	const a = "p/uploads/A/"
	for _, tc := range []struct {
		key  string
		want []string
	}{
		{key: a + "inner/uploads/B/manifest.json.gz", want: []string{a + "inner/uploads/B/"}},
		{key: a + "uploads/B/x", want: []string{a + "uploads/B/"}},
		{key: a + "inner//uploads/B/x", want: []string{a + "inner//uploads/B/"}},
		{key: a + "x/uploads/B/y/uploads/C/manifest.json", want: []string{a + "x/uploads/B/", a + "x/uploads/B/y/uploads/C/"}},
		{key: a + "myuploads/B/x"},
		{key: a + "inner/uploads/B/"},
		{key: a + "inner/uploads//x"},
		{key: a + "inner/uploads/B"},
		{key: a + "inner/uploads/../x"},
		{key: a + "inner/uploads/./x"},
		{key: a + "shard-0/chunk-0.tar.zst"},
		{key: "q/uploads/A/inner/uploads/B/x"},
		{key: "p/uploads/A"},
	} {
		assert.Equal(t, tc.want, newNestedUploads("p", nil, []string{a}).rootsOf(tc.key), tc.key)
	}
	own := newNestedUploads("p", nil, []string{a, a + "inner/uploads/B/"})
	assert.Empty(t, own.rootsOf(a+"inner/uploads/B/x"), "an own root is no nested one")
}

// TestNewNestedUploads pins a command's own roots: each upload root at the
// prefix one of its keys is in, in either spelling, and each extra root.
func TestNewNestedUploads(t *testing.T) {
	n := newNestedUploads("p", []string{"p/uploads/A/x", "p//uploads/A/y", "q/z", "p/uploads/A/w"},
		[]string{"/p/uploads/A/", ""}, []string{"x/y/uploads/A/"})
	assert.Equal(t, []string{"/p/uploads/A/", "p//uploads/A/", "p/uploads/A/", "x/y/uploads/A/"}, n.own)
}

// TestNestedParent pins the prefix the upload at a nested root was stored
// under, where a direct upload before v0.31.0 stored its files.
func TestNestedParent(t *testing.T) {
	for r, want := range map[string]string{
		"p/uploads/A/inner/uploads/B/":  "p/uploads/A/inner/",
		"p/uploads/A/uploads/B/":        "p/uploads/A/",
		"p/uploads/A/inner//uploads/B/": "p/uploads/A/inner//",
		"/p/uploads/A/x/uploads/B/":     "/p/uploads/A/x/",
	} {
		assert.Equal(t, want, nestedParent(r), r)
	}
}

// TestNestedUploads_Touching pins which nested roots a command's keys touch:
// each marked one a key is in, or beside, under the prefix its upload was
// stored under, and no unmarked one. One stored right in the command's own
// root (E) is touched only by what is in it, not by the command's own
// objects beside it.
func TestNestedUploads_Touching(t *testing.T) {
	const a = "p/uploads/A/"
	b, c, d, e := a+"inner/uploads/B/", a+"x/uploads/C/", a+"files/y/uploads/D/", a+"uploads/E/"
	n := newNestedUploads("p", nil, []string{a})
	n.named = func(k string) bool { return k == b+"files/b.txt" || k == d+"files/d.txt" }
	n.addTrees(a) // D is in A's tree, B isn't
	n.object(b + "manifest.json.gz")
	n.object(b + "files/b.txt") // marks B though A's manifest names it: B isn't in A's files/ (#2964 review, round 1)
	n.multipart(c + "shard-0/chunk-0.tar.zst")
	n.object(d + "files/d.txt") // D holds nothing that marks it
	n.object(a + "shard-0/chunk-0.tar.zst")
	n.object(e + "manifest.json.gz")
	for _, tc := range []struct {
		name  string
		keys  []string
		roots []string
		count int
	}{
		{name: "the upload's own", keys: []string{a + "shard-0/chunk-0.tar.zst", a + "manifest.json.gz"}},
		{name: "in B's root", keys: []string{b + "files/b.txt", a + "manifest.json.gz"}, roots: []string{b}, count: 1},
		{name: "beside B's root", keys: []string{a + "inner/legacy.txt"}, roots: []string{b}, count: 1},
		{name: "a multipart upload in C's", keys: []string{c + "shard-0/chunk-0.tar.zst"}, roots: []string{c}, count: 1},
		{name: "D's, which holds nothing that marks it", keys: []string{d + "files/d.txt"}},
		{name: "every one", keys: []string{b + "manifest.json.gz", b + "manifest.json.gz", c + "z"}, roots: []string{b, c},
			count: 2},
		{name: "in E's, right in the own root", keys: []string{e + "manifest.json.gz", a + "manifest.json.gz",
			a + "files/a.txt"}, roots: []string{e}, count: 1},
		{name: "beside E's, the upload's own", keys: []string{a + "legacy.txt", a + "files/uploads.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := n.touching(tc.keys)
			var roots []string
			for _, r := range got.roots {
				roots = append(roots, r.root)
			}
			assert.Equal(t, tc.roots, roots)
			assert.Equal(t, tc.count, got.keys)
		})
	}
	got := n.touching([]string{b + "x", c + "x"})
	require.Len(t, got.roots, 2)
	assert.Equal(t, "manifest.json.gz, files/b.txt", got.roots[0].holding())
	assert.Equal(t, "a multipart upload at shard-0/chunk-0.tar.zst", got.roots[1].holding())
}

// TestNestedTouched_Refusal pins the refusal: nil for no nested root; each
// root named, the first ten; how to check one; the flag; and, for a
// marker the command's own manifest names, that it may be its own file and
// how to tell.
func TestNestedTouched_Refusal(t *testing.T) {
	assert.NoError(t, nestedTouched{}.refusal("b", "refusing", "upload A's", nil))

	n := newNestedUploads("p", nil, []string{"p/uploads/A/"})
	for i := range 12 {
		n.object(fmt.Sprintf("p/uploads/A/s/uploads/B%02d/manifest.json.gz", i))
	}
	n.object("p/uploads/A/s/uploads/B00/manifest.partial.json.gz")
	n.object("p/uploads/A/s/uploads/B00/shard-0/chunk-0.tar.zst")
	n.object("p/uploads/A/s/uploads/B00/shard-0/chunk-1.tar.zst")
	touched := n.touching([]string{"p/uploads/A/s/x"})
	require.Len(t, touched.roots, 12)
	named := func(k string) bool { return k == "p/uploads/A/s/uploads/B01/manifest.json.gz" }
	err := touched.refusal("b", "refusing to prune dataset D, so nothing was changed", "dataset D's", named)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "refusing to prune dataset D, so nothing was changed: 1 object(s) it "+
		"would delete are in, or beside, 12 upload root(s)"), err.Error())
	assert.Contains(t, err.Error(), "(a manifest, a chunk or a file under files/ (unless a manifest it read names it, in its own files/))",
		"one that aborts no multipart upload isn't marked by one")
	touched.multiparts = true // as delete's are: it aborts them
	err = touched.refusal("b", "refusing to delete upload A, so nothing was deleted", "upload A's", named)
	require.Error(t, err)
	msg := err.Error()
	assert.True(t, strings.HasPrefix(msg, "refusing to delete upload A, so nothing was deleted: 1 object(s) or "+
		"multipart upload(s) it would delete or abort are in"), msg)
	assert.Contains(t, msg, "(a manifest, a chunk, a file under files/ (unless a manifest it read names it, in its own files/), "+
		"or a multipart upload)", msg)
	assert.Contains(t, msg, "in, or beside, 12 upload root(s) inside its own", msg)
	assert.Contains(t, msg, nestedUploadsIssue, msg)
	assert.Contains(t, msg, "\n  - s3://b/p/uploads/A/s/uploads/B00/, which holds manifest.json.gz, manifest.partial.json.gz, "+
		"shard-0/chunk-0.tar.zst and 1 more", msg)
	assert.Contains(t, msg, "\n  - s3://b/p/uploads/A/s/uploads/B09/", msg)
	assert.NotContains(t, msg, "B10/", "only the first ten are named")
	assert.Contains(t, msg, "\n  ... and 2 more", msg)
	assert.Contains(t, msg, "\n  cargoship list s3://b/p/uploads/A/s/uploads/B00\n", msg)
	assert.Contains(t, msg, "s3://b/p/uploads/A/s/uploads/B01/manifest.json.gz may be upload A's own file", msg)
	assert.Contains(t, msg, "head-object --bucket b --key p/uploads/A/s/uploads/B01/manifest.json.gz", msg)
	assert.Contains(t, msg, "--"+allowNestedUploadsFlag, msg)
	assert.Equal(t, 1, strings.Count(msg, "may be upload A's own file"), "only a file it names gets the hint")
}

// TestNestedTouched_RefusalSaysHowToCheckEachRoot pins #2982: the refusal
// gave the cargoship list command for its first root alone, and said list
// lists the upload stored there, if one is. list reads only a final
// manifest, so a root it can't read may still hold an upload that is
// running or was interrupted, and one who took its failure for "nothing
// there" passed the flag and deleted it. It gives the checks for each root,
// the first ten, and says what a failed list means and to wait if anything
// there is recent, before the flag. Review round 1: aws s3 ls shows no
// multipart upload that hasn't completed, all a root may hold of a running
// upload, so each root's checks list those too.
func TestNestedTouched_RefusalSaysHowToCheckEachRoot(t *testing.T) {
	n := newNestedUploads("p", nil, []string{"p/uploads/A/"})
	for i := range 12 {
		n.object(fmt.Sprintf("p/uploads/A/s/uploads/B%02d/files/b.txt", i))
	}
	n.object("p/uploads/A/my dir/uploads/C/manifest.partial.json.gz")
	touched := n.touching([]string{"p/uploads/A/s/x", "p/uploads/A/my dir/x"})
	require.Len(t, touched.roots, 13)
	err := touched.refusal("b", "refusing to delete upload A, so nothing was deleted", "upload A's", nil)
	require.Error(t, err)
	msg := err.Error()
	check := func(root string) string {
		return "\n  cargoship list " + shellarg.Quote("s3://b/"+strings.TrimSuffix(root, "/")) +
			"\n  aws s3 ls --recursive " + shellarg.Quote("s3://b/"+root) +
			"\n  aws s3api list-multipart-uploads --bucket b --prefix " + shellarg.Quote(root)
	}
	assert.Contains(t, msg, check("p/uploads/A/my dir/uploads/C/"), "a root's checks are quoted for the shell")
	for i := range 9 {
		assert.Contains(t, msg, check(fmt.Sprintf("p/uploads/A/s/uploads/B%02d/", i)), "each root's checks, the first ten")
	}
	assert.NotContains(t, msg, "cargoship list s3://b/p/uploads/A/s/uploads/B09", "only the first ten")
	assert.Contains(t, msg, "\n  ... and 3 more root(s), each checked the same way", msg)
	for _, want := range []string{
		"cargoship list lists an upload only once it has saved its final manifest",
		"a root it can't read may still hold an upload that is still running, or was interrupted",
		"aws s3 ls --recursive lists the objects a root holds, and when each was written, but no multipart upload " +
			"that hasn't completed",
		"aws s3api list-multipart-uploads lists those, and when each began",
		"CloudTrail's PutObject and CreateMultipartUpload events say who wrote them",
		"If anything there is recent, an object or a multipart upload, an upload may still be storing there: wait, " +
			"and check again",
	} {
		assert.Contains(t, msg, want, msg)
	}
	assert.NotContains(t, msg, "which lists the upload stored there, if one is", msg)
	before, flag := strings.Index(msg, "check each root"), strings.Index(msg, "--"+allowNestedUploadsFlag+" deletes them")
	assert.True(t, before >= 0 && before < flag, "the checks come before the flag:\n%s", msg)
}

// TestNestedTouched_Print pins what a command with --allow-nested-uploads
// says before it deletes and once it did: each nested root, and which
// budget entries of an upload there stay open.
func TestNestedTouched_Print(t *testing.T) {
	var none bytes.Buffer
	nestedTouched{}.printTaken(&none, "b", "   ")
	nestedTouched{}.printDeleted(&none, "b", "   ")
	assert.Empty(t, none.String())

	n := newNestedUploads("p", nil, []string{"p/uploads/A/"})
	n.object("p/uploads/A/inner/uploads/B/manifest.json.gz")
	touched := n.touching([]string{"p/uploads/A/inner/uploads/B/manifest.json.gz"})
	var pruned bytes.Buffer
	touched.printTaken(&pruned, "b", "  ")
	assert.Contains(t, pruned.String(), "  Nested uploads:   1 object(s) in, or beside, 1 upload root(s)")
	touched.multiparts = true
	var before, after bytes.Buffer
	touched.printTaken(&before, "b", "   ")
	touched.printDeleted(&after, "b", "   ")
	assert.Contains(t, before.String(), "   Nested uploads:   1 object(s) or multipart upload(s) in, or beside, 1 upload root(s)")
	assert.Contains(t, before.String(), "\n     - s3://b/p/uploads/A/inner/uploads/B/, which holds manifest.json.gz\n")
	assert.Contains(t, after.String(), "\n     - s3://b/p/uploads/A/inner/uploads/B/\n")
	assert.Contains(t, after.String(), "cargoship budget reconcile PROJECT --apply closes it.")
}

// TestNestedUploads_HoldsEachOnce pins that a nested root holds each of its
// markers once, and in a set: an inner upload of 100,000 chunks, listed
// with its own root's, made a list scan for each one 5e9 compares (#2935
// review). An object and a multipart upload at the same key are each held.
func TestNestedUploads_HoldsEachOnce(t *testing.T) {
	const r = "p/uploads/A/inner/uploads/B/"
	n := newNestedUploads("p", nil, []string{"p/uploads/A/"})
	const chunks = 100_000
	for range 2 {
		for i := range chunks {
			n.object(fmt.Sprintf("%sshard-%d/chunk-%d.tar.zst", r, i%16, i))
		}
	}
	n.multipart(r + "shard-0/chunk-0.tar.zst")
	n.multipart(r + "shard-0/chunk-0.tar.zst")
	require.Contains(t, n.roots, r)
	assert.Len(t, n.roots[r].objects, chunks)
	assert.Equal(t, []string{r + "shard-0/chunk-0.tar.zst"}, n.roots[r].multiparts)
	got := n.touching([]string{r + "manifest.json.gz"})
	require.Len(t, got.roots, 1)
	assert.Equal(t, fmt.Sprintf("shard-0/chunk-0.tar.zst, shard-1/chunk-1.tar.zst, shard-2/chunk-2.tar.zst and %d more",
		chunks-2), got.roots[0].holding())
}

// TestNestedUploads_Look pins what the look lists: the objects of each own
// root an object the command deletes is in, and, for delete, which aborts
// them, the multipart uploads of each one it deletes or aborts in (look);
// none a seen listing holds whole; with again, only the nested roots the
// objects it deletes are in. Prune's look lists no multipart upload
// (lookObjects), and its texts don't name one.
func TestNestedUploads_Look(t *testing.T) {
	const a, q = "p/uploads/A/", "p/uploads/Q/"
	b, c, d := a+"inner/uploads/B/", a+"files/x/uploads/C/", a+"y/uploads/D/"
	srv := s3listtest.NewServer(t, s3listtest.Keys(a+"manifest.json.gz", b+"manifest.json.gz", c+"files/c.txt",
		q+"inner/uploads/E/manifest.json.gz"), []s3listtest.Upload{{Key: d + "shard-0/chunk-0.tar.zst", UploadID: "up-d"}})
	ctx := context.Background()
	lists := func(from int) (objects, multiparts []string) {
		for _, r := range srv.Requests()[from:] {
			if r.Has("uploads") {
				multiparts = append(multiparts, r.Get("prefix"))
			} else {
				objects = append(objects, r.Get("prefix"))
			}
		}
		return objects, multiparts
	}
	roots := func(n *nestedUploads) []string {
		var out []string
		for r := range n.roots {
			out = append(out, r)
		}
		slices.Sort(out)
		return out
	}

	n := newNestedUploads("p", nil, []string{a, q})
	n.named = func(k string) bool { return k == c+"files/c.txt" } // A's own, in its tree
	n.addTrees(a)
	require.NoError(t, n.look(ctx, srv.Client(), "b", []string{a + "manifest.json.gz"}, nil, nestedSeen{}, false))
	objects, multiparts := lists(0)
	assert.Equal(t, []string{a}, objects, "only the own root it deletes from is listed")
	assert.Equal(t, []string{a}, multiparts)
	assert.Equal(t, []string{b, d}, roots(n), "C's holds nothing that marks it")
	assert.True(t, n.touching([]string{d + "x"}).multiparts)

	from := len(srv.Requests())
	n = newNestedUploads("p", nil, []string{a})
	n.named = func(k string) bool { return k == c+"files/c.txt" }
	n.addTrees(a)
	require.NoError(t, n.look(ctx, srv.Client(), "b", []string{a + "manifest.json.gz"}, nil, nestedSeen{
		objects: []string{b + "manifest.json.gz"}, objectRoots: []string{a},
		multiparts: []string{d + "shard-0/chunk-0.tar.zst"}, multipartRoots: []string{a}}, false))
	objects, multiparts = lists(from)
	assert.Empty(t, objects, "what was listed whole isn't again")
	assert.Empty(t, multiparts)
	assert.Equal(t, []string{b, d}, roots(n), "what was listed is taken in")

	from = len(srv.Requests())
	n = newNestedUploads("p", nil, []string{a})
	n.named = func(k string) bool { return k == c+"files/c.txt" }
	n.addTrees(a)
	require.NoError(t, n.look(ctx, srv.Client(), "b", []string{b + "files/b.txt", a + "manifest.json.gz"}, nil,
		nestedSeen{multipartRoots: []string{a}}, true))
	objects, multiparts = lists(from)
	assert.Equal(t, []string{b}, objects, "again, only the nested roots what it deletes is in")
	assert.Empty(t, multiparts)
	assert.Equal(t, []string{b}, roots(n))

	from = len(srv.Requests())
	n = newNestedUploads("p", nil, []string{a})
	require.NoError(t, n.lookObjects(ctx, srv.Client(), "b", []string{b + "files/b.txt"}, nestedSeen{}, false))
	objects, multiparts = lists(from)
	assert.Equal(t, []string{a}, objects)
	assert.Empty(t, multiparts, "prune lists no multipart upload")
	assert.Equal(t, []string{c, b}, roots(n), "C's file, which no manifest it read names, marks it (#2964)")
	assert.False(t, n.touching([]string{b + "x"}).multiparts, "nor do its texts name one")
}

// TestNestedUploads_UnnamedFile pins #2964's marker: a file under a nested
// root's files/ marks it, as a direct upload's that saved no manifest yet.
// Round 1: whatever names it, unless the root is in the files/ of one of the
// command's own roots whose upload may store its tree there (trees), and a
// manifest the command read names it, as its own web tree's
// uploads/<x>/files/: a planted manifest can name each of B's files. A
// chunked upload has no such tree, and one with no manifest read names
// nothing. A file in its tree that no manifest names is noted as one its own
// upload may have stored (unnamed).
func TestNestedUploads_UnnamedFile(t *testing.T) {
	const a = "p/uploads/A/"
	b, w := a+"inner/uploads/B/", a+"files/site/uploads/pwa/"
	namesW := func(k string) bool { return k == w+"files/app.js" }
	for _, tc := range []struct {
		name    string
		named   func(string) bool
		tree    bool // A may store its tree under its files/
		key     string
		want    []string
		unnamed string
		ownHint bool // the refusal says the command's manifest names it, and it may be its own
	}{
		{name: "another upload's file", named: namesW, tree: true, key: b + "files/b.txt", want: []string{b}},
		{name: "another upload's file A's manifest names", named: func(k string) bool { return k == b+"files/b.txt" },
			tree: true, key: b + "files/b.txt", want: []string{b}, ownHint: true},
		{name: "a file deeper in files/", named: func(string) bool { return false }, tree: true, key: b + "files/sub/b2.txt",
			want: []string{b}},
		{name: "the command's own tree's", named: namesW, tree: true, key: w + "files/app.js"},
		{name: "its own tree's, that no manifest names", named: namesW, tree: true, key: w + "files/late.js",
			want: []string{w}, unnamed: w + "files/late.js"},
		{name: "a chunked upload's", named: namesW, key: w + "files/app.js", want: []string{w}},
		{name: "a tree stored right in its root, as before v0.44.0", named: func(k string) bool {
			return k == a+"site/uploads/pwa/files/app.js"
		}, tree: true, key: a + "site/uploads/pwa/files/app.js", want: []string{a + "site/uploads/pwa/"}, ownHint: true},
		{name: "files/ alone", named: func(string) bool { return false }, tree: true, key: b + "files/"},
		{name: "no manifest read", tree: true, key: w + "files/app.js", want: []string{w}, unnamed: w + "files/app.js"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNestedUploads("p", nil, []string{a})
			n.named = tc.named
			if tc.tree {
				n.addTrees(n.own...)
			}
			n.object(tc.key)
			var got []string
			for r := range n.roots {
				got = append(got, r)
			}
			assert.Equal(t, tc.want, got)
			if len(got) == 1 {
				assert.Equal(t, tc.unnamed, n.roots[got[0]].unnamed)
			}
			err := n.touching([]string{tc.key}).refusal("bk", "refusing", "upload A's", tc.named)
			if tc.unnamed != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "s3://bk/"+tc.unnamed+" may be upload A's own file, though no manifest it "+
					"read names it: it is under upload A's files/, where an interrupted run", err.Error())
			} else if err != nil {
				assert.NotContains(t, err.Error(), "though no manifest it read names it", err.Error())
			}
			if tc.ownHint {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "s3://bk/"+tc.key+" may be upload A's own file: its manifest names it",
					err.Error())
			}
		})
	}
}

// TestNestedUploads_HoldsOneFileARootsFilesMarkItBy pins #2964 review,
// round 2, 3: each file under a nested root's files/ marks it, so holding
// each kept every key of a manifest-less upload in memory, half a million
// for one of half a million files, and listed each in the refusal. The root
// holds the first, and counts the rest, once each, though a look again lists
// the root a second time.
func TestNestedUploads_HoldsOneFileARootsFilesMarkItBy(t *testing.T) {
	const a, files = "p/uploads/A/", 1000
	b := a + "inner/uploads/B/"
	var keys []string
	for i := range files {
		keys = append(keys, fmt.Sprintf("%sfiles/f%04d.txt", b, i))
	}
	srv := s3listtest.NewServer(t, s3listtest.Keys(append([]string{a + "a.txt"}, keys...)...), nil)
	n := newNestedUploads("p", nil, []string{a})
	n.named = func(string) bool { return false }
	ctx := context.Background()
	require.NoError(t, n.lookObjects(ctx, srv.Client(), "b", []string{a + "a.txt"}, nestedSeen{}, false))
	require.NoError(t, n.lookObjects(ctx, srv.Client(), "b", []string{keys[0]}, nestedSeen{}, true))
	require.Contains(t, n.roots, b)
	assert.LessOrEqual(t, len(n.roots[b].objects), 1, "a root holds one of the files that mark it")
	got := n.touching([]string{keys[0]})
	require.Len(t, got.roots, 1)
	assert.Equal(t, fmt.Sprintf("files/f0000.txt and %d more", files-1), got.roots[0].holding(),
		"counted once each, though listed twice")
	err := got.refusal("bk", "refusing", "upload A's", n.named)
	require.Error(t, err)
	assert.Less(t, len(err.Error()), 4000, "the refusal lists no file but the first")
}

// TestFilesTree pins which uploads may store a tree under files/ in their
// roots: a direct one, and one whose manifest wasn't read or records no
// chunk yet; not a chunked one.
func TestFilesTree(t *testing.T) {
	assert.True(t, filesTree(nil))
	assert.True(t, filesTree(&manifest.Manifest{Files: []manifest.FileEntry{{Path: "a.txt"}}}))
	assert.True(t, filesTree(&manifest.Manifest{}))
	assert.False(t, filesTree(&manifest.Manifest{TotalChunks: 1}))
	assert.False(t, filesTree(&manifest.Manifest{Chunks: []manifest.ChunkEntry{{}}}))
}

// TestCleanedPrefix pins a prefix as path.Join cleans it (#2964), and the
// prefixes that clean to nothing a key could be under.
func TestCleanedPrefix(t *testing.T) {
	for p, want := range map[string]string{
		"p/":        "p/",
		"p//":       "p/",
		"/p//":      "/p/",
		"x//y/":     "x/y/",
		"x/./y/":    "x/y/",
		"x/z/../y/": "x/y/",
		"./":        "",
		"/":         "",
		"x/../":     "",
		"../x/":     "",
	} {
		assert.Equal(t, want, cleanedPrefix(p), p)
	}
}

// TestNestedUploads_TouchingCleaned pins #2964's matching once cleaned: a
// file a direct upload before v0.31.0 keyed path.Join(prefix, path), beside
// a root it stored at the prefix as given (p// and x//y), and one from
// v0.31.0 to v0.51.x keyed under the root's cleaned spelling, touch that
// root. A root right in the command's own, in a spelling that cleans to it,
// is still touched only by what is in it.
func TestNestedUploads_TouchingCleaned(t *testing.T) {
	const a = "p/uploads/A/"
	b, c, e := a+"inner//uploads/B/", a+"x//y/uploads/C/", a+"/uploads/E/"
	n := newNestedUploads("p", nil, []string{a})
	n.named = func(string) bool { return true }
	for _, r := range []string{b, c, e} {
		n.object(r + "manifest.json.gz")
	}
	for _, tc := range []struct {
		key  string
		want []string
	}{
		{key: a + "inner//legacy.txt", want: []string{b}},
		{key: a + "inner/legacy.txt", want: []string{b}},          // before v0.31.0, for p//
		{key: a + "x/y/legacy.txt", want: []string{c}},            // before v0.31.0, for x//y
		{key: a + "x/y/uploads/C/a.txt", want: []string{c}},       // v0.31.0 to v0.43.x
		{key: a + "x/y/uploads/C/files/a.txt", want: []string{c}}, // v0.44.0 to v0.51.x
		{key: a + "inner2/legacy.txt"},
		{key: a + "manifest.json.gz"},                              // A's own, beside E's
		{key: a + "files/a.txt"},                                   // A's own, beside E's
		{key: a + "uploads/E/manifest.json.gz", want: []string{e}}, // E's, cleaned
		{key: e + "manifest.json.gz", want: []string{e}},
	} {
		got := n.touching([]string{tc.key})
		var roots []string
		for _, r := range got.roots {
			roots = append(roots, r.root)
		}
		assert.Equal(t, tc.want, roots, tc.key)
	}
	got := n.touching([]string{a + "inner/legacy.txt", "p//uploads/A/inner/legacy.txt"})
	assert.Equal(t, 1, got.keys, "a key and its pre-#1012 twin, as prune deletes both, are one object")
}
