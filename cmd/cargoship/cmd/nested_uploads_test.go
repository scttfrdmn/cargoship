package cmd

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
// stored under, and no unmarked one.
func TestNestedUploads_Touching(t *testing.T) {
	const a = "p/uploads/A/"
	b, c, d := a+"inner/uploads/B/", a+"x/uploads/C/", a+"y/uploads/D/"
	n := newNestedUploads("p", nil, []string{a})
	n.object(b + "manifest.json.gz")
	n.object(b + "files/b.txt") // marks nothing
	n.multipart(c + "shard-0/chunk-0.tar.zst")
	n.object(d + "files/d.txt") // D holds nothing that marks it
	n.object(a + "shard-0/chunk-0.tar.zst")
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
	err := touched.refusal("b", "refusing to delete upload A, so nothing was deleted", "upload A's", named)
	require.Error(t, err)
	msg := err.Error()
	assert.True(t, strings.HasPrefix(msg, "refusing to delete upload A, so nothing was deleted: 1 object(s)"), msg)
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
	var before, after bytes.Buffer
	touched.printTaken(&before, "b", "   ")
	touched.printDeleted(&after, "b", "   ")
	assert.Contains(t, before.String(), "   Nested uploads:   1 object(s) or multipart upload(s) in, or beside, 1 upload root(s)")
	assert.Contains(t, before.String(), "\n     - s3://b/p/uploads/A/inner/uploads/B/, which holds manifest.json.gz\n")
	assert.Contains(t, after.String(), "\n     - s3://b/p/uploads/A/inner/uploads/B/\n")
	assert.Contains(t, after.String(), "cargoship budget reconcile PROJECT --apply closes it.")
}
