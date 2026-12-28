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
	b, c, d, e := a+"inner/uploads/B/", a+"x/uploads/C/", a+"y/uploads/D/", a+"uploads/E/"
	n := newNestedUploads("p", nil, []string{a})
	n.named = func(k string) bool { return k == b+"files/b.txt" || k == d+"files/d.txt" } // A's own tree's
	n.object(b + "manifest.json.gz")
	n.object(b + "files/b.txt") // marks nothing: A's manifest names it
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
	assert.Equal(t, "manifest.json.gz", got.roots[0].holding())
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
	assert.Contains(t, err.Error(), "(a manifest, a chunk or a file under files/ that no manifest it read names)",
		"one that aborts no multipart upload isn't marked by one")
	touched.multiparts = true // as delete's are: it aborts them
	err = touched.refusal("b", "refusing to delete upload A, so nothing was deleted", "upload A's", named)
	require.Error(t, err)
	msg := err.Error()
	assert.True(t, strings.HasPrefix(msg, "refusing to delete upload A, so nothing was deleted: 1 object(s) or "+
		"multipart upload(s) it would delete or abort are in"), msg)
	assert.Contains(t, msg, "(a manifest, a chunk, a file under files/ that no manifest it read names, or a multipart "+
		"upload)", msg)
	assert.Contains(t, msg, "in, or beside, 12 upload root(s) inside its own", msg)
	assert.Contains(t, msg, nestedUploadsIssue, msg)
	assert.Contains(t, msg, "\n  - s3://b/p/uploads/A/s/uploads/B00/, which holds manifest.json.gz, manifest.partial.json.gz, "+
		"shard-0/chunk-0.tar.zst and 1 more", msg)
	assert.Contains(t, msg, "\n  - s3://b/p/uploads/A/s/uploads/B09/", msg)
	assert.NotContains(t, msg, "B10/", "only the first ten are named")
	assert.Contains(t, msg, "\n  ... and 2 more", msg)
	assert.Contains(t, msg, "cargoship list s3://b/p/uploads/A/s/uploads/B00.", msg)
	assert.Contains(t, msg, "s3://b/p/uploads/A/s/uploads/B01/manifest.json.gz may be upload A's own file", msg)
	assert.Contains(t, msg, "head-object --bucket b --key p/uploads/A/s/uploads/B01/manifest.json.gz", msg)
	assert.Contains(t, msg, "--"+allowNestedUploadsFlag, msg)
	assert.Equal(t, 1, strings.Count(msg, "may be upload A's own file"), "only a file it names gets the hint")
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
	b, c, d := a+"inner/uploads/B/", a+"x/uploads/C/", a+"y/uploads/D/"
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
	n.named = func(k string) bool { return k == c+"files/c.txt" } // A's own
	require.NoError(t, n.look(ctx, srv.Client(), "b", []string{a + "manifest.json.gz"}, nil, nestedSeen{}, false))
	objects, multiparts := lists(0)
	assert.Equal(t, []string{a}, objects, "only the own root it deletes from is listed")
	assert.Equal(t, []string{a}, multiparts)
	assert.Equal(t, []string{b, d}, roots(n), "C's holds nothing that marks it")
	assert.True(t, n.touching([]string{d + "x"}).multiparts)

	from := len(srv.Requests())
	n = newNestedUploads("p", nil, []string{a})
	n.named = func(k string) bool { return k == c+"files/c.txt" }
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
	assert.Equal(t, []string{b, c}, roots(n), "C's file, which no manifest it read names, marks it (#2964)")
	assert.False(t, n.touching([]string{b + "x"}).multiparts, "nor do its texts name one")
}

// TestNestedUploads_UnnamedFile pins #2964's marker: a file under a nested
// root's files/ marks it when no manifest the command read names it, as a
// direct upload's that saved no manifest yet; one the command's manifest
// names, as its own web tree's uploads/<x>/files/, marks nothing. A command
// that read no manifest names nothing.
func TestNestedUploads_UnnamedFile(t *testing.T) {
	const a = "p/uploads/A/"
	b, w := a+"inner/uploads/B/", a+"files/site/uploads/pwa/"
	for _, tc := range []struct {
		name  string
		named func(string) bool
		key   string
		want  []string
	}{
		{name: "another upload's file", named: func(k string) bool { return k == w+"files/app.js" }, key: b + "files/b.txt",
			want: []string{b}},
		{name: "a file deeper in files/", named: func(string) bool { return false }, key: b + "files/sub/b2.txt",
			want: []string{b}},
		{name: "the command's own tree's", named: func(k string) bool { return k == w+"files/app.js" },
			key: w + "files/app.js"},
		{name: "files/ alone", named: func(string) bool { return false }, key: b + "files/"},
		{name: "no manifest read", key: w + "files/app.js", want: []string{w}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNestedUploads("p", nil, []string{a})
			n.named = tc.named
			n.object(tc.key)
			var got []string
			for r := range n.roots {
				got = append(got, r)
			}
			assert.Equal(t, tc.want, got)
		})
	}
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
