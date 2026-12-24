package cmd

import (
	"bytes"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNestedRootsOf pins which upload roots of a key delete takes for those
// of an upload stored inside the one it deletes (#2877): those inside one of
// its own roots, the deepest first, in every spelling, and none for the
// upload's own objects.
func TestNestedRootsOf(t *testing.T) {
	own := uploadRoots("p", "A")
	for _, tc := range []struct {
		key  string
		want []string
	}{
		{"p/uploads/A/shard-0/chunk-0.tar.zst", nil},
		{"p/uploads/A/files/a.txt", nil},
		{"p/uploads/A/manifest.json.gz", nil},
		{"p/uploads/A/inner/uploads/B/manifest.json.gz",
			[]string{"p/uploads/A/inner/uploads/B/", "p/uploads/A/inner//uploads/B/"}},
		{"p/uploads/A/inner/uploads/B/x/uploads/C/f",
			[]string{"p/uploads/A/inner/uploads/B/x/uploads/C/", "p/uploads/A/inner/uploads/B/x//uploads/C/",
				"p/uploads/A/inner/uploads/B/", "p/uploads/A/inner//uploads/B/"}},
		{"p//uploads/A/inner/uploads/B/f", []string{"p//uploads/A/inner/uploads/B/", "p//uploads/A/inner//uploads/B/"}},
		{"q/uploads/B/f", nil}, // not under A
	} {
		assert.Equal(t, tc.want, nestedRootsOf(own, tc.key), tc.key)
	}
}

// TestHeldNestedRoots pins that a root inside the upload's own holds an
// upload's manifest when the listing has an object with a manifest object's
// name directly in it, and not for one further down, or in the upload's own
// root, or named otherwise.
func TestHeldNestedRoots(t *testing.T) {
	own := uploadRoots("p", "A")
	listed := existingSet{
		"p/uploads/A/manifest.json.gz":                          1, // the upload's own
		"p/uploads/A/inner/uploads/B/manifest.json.gz":          1,
		"p/uploads/A/inner/uploads/B/files/x/manifest.json":     1, // a file of B's, deeper
		"p/uploads/A/inner/uploads/C/manifest.txt":              1, // no manifest object's name
		"p/uploads/A/inner//uploads/D/manifest.partial.json.gz": 1,
		"p/uploads/A/files/site/manifest.json":                  1, // in no upload root
	}
	assert.Equal(t, map[string]bool{"p/uploads/A/inner/uploads/B/": true, "p/uploads/A/inner//uploads/D/": true},
		heldNestedRoots(own, listed))
}

// TestManifestObjectsNamed pins the test of a root's objects named like a
// manifest being files the deleted upload's manifest names.
func TestManifestObjectsNamed(t *testing.T) {
	const root = "p/uploads/A/files/site/uploads/pwa/"
	listed := existingSet{root + "manifest.json": 1, root + "icon.png": 1, root + "deeper/manifest.json": 1}
	assert.True(t, manifestObjectsNamed(root, listed, map[string]bool{root + "manifest.json": true}))
	assert.False(t, manifestObjectsNamed(root, listed, map[string]bool{}), "an object no manifest names")
	assert.False(t, manifestObjectsNamed("p/uploads/A/x/uploads/B/", listed, map[string]bool{}),
		"a root that holds none")
}

// TestKeepNestedOpen pins that delete leaves open, and names, a stale
// multipart upload in an upload root inside its own (#2877), and aborts the
// rest.
func TestKeepNestedOpen(t *testing.T) {
	own := uploadRoots("p", "A")
	mpu := func(key string) types.MultipartUpload { return types.MultipartUpload{Key: aws.String(key)} }
	open := &openUploads{stale: []types.MultipartUpload{mpu("p/uploads/A/shard-0/chunk-0.tar.zst"),
		mpu("p/uploads/A/inner/uploads/B/shard-0/chunk-0.tar.zst"), mpu("p//uploads/A/x/uploads/C/files/big.bin")}}
	kept := keepNestedOpen(open, own)
	assert.Equal(t, []string{"p/uploads/A/shard-0/chunk-0.tar.zst"}, mpuKeys(open.stale))
	assert.Equal(t, []string{"p/uploads/A/inner/uploads/B/shard-0/chunk-0.tar.zst", "p//uploads/A/x/uploads/C/files/big.bin"},
		mpuKeys(kept))
	assert.Nil(t, keepNestedOpen(nil, own))

	var w bytes.Buffer
	printKeptNestedOpen(&w, "b", own, kept)
	assert.Contains(t, w.String(), "Not aborted:      2 multipart upload(s)")
	assert.Contains(t, w.String(), "s3://b/p/uploads/A/inner/uploads/B/ (1)")
	assert.Contains(t, w.String(), "s3://b/p//uploads/A/x/uploads/C/ (1)")
}

// TestNestedUploads pins what a nestedUploads keeps, says and refuses.
func TestNestedUploads(t *testing.T) {
	n := &nestedUploads{
		held:   map[string]string{"r/B/m": "r/B/", "r/B/c": "r/B/", "r/U/f": "r/U/"},
		read:   map[string]bool{"r/B/": true},
		unheld: map[string]string{"r/N/x": "r/N/"},
		named:  map[string][]string{"r/inner/legacy.txt": {"B"}},
	}
	assert.Equal(t, []string{"a", "z"}, n.leave([]string{"a", "r/B/m", "r/N/x", "r/inner/legacy.txt", "r/U/f", "z"}))
	assert.Equal(t, []string{"r/B/c", "r/B/m", "r/N/x", "r/U/f", "r/inner/legacy.txt"}, n.keptKeys())
	require.NoError(t, n.refusal("b", "A", false))

	var w bytes.Buffer
	n.print(&w, "b")
	out := w.String()
	assert.Contains(t, out, "Not deleted:      2 object(s) in the root of an upload stored inside this one's")
	assert.Contains(t, out, "s3://b/r/B/ (2 object(s))")
	assert.Contains(t, out, "Not deleted:      1 object(s) in an upload root inside this upload's that holds an object "+
		"named like an upload's manifest, which can't be read as one")
	assert.Contains(t, out, "s3://b/r/U/ (1 object(s))")
	assert.Contains(t, out, "Not deleted:      1 object(s) in an upload root inside this upload's that holds no manifest")
	assert.Contains(t, out, "Not deleted:      1 object(s) that the manifest of an upload stored inside this one's root "+
		"names (B)")
	assert.Contains(t, out, "s3://b/r/inner/legacy.txt")

	n.add(&nestedUploads{held: map[string]string{}, read: map[string]bool{}, unheld: map[string]string{},
		named:      map[string][]string{"r/B/m": {"C"}, "r/inner/legacy.txt": {"B", "C"}, "r/other": {"C"}},
		unreadable: []nestedUnreadable{{root: "r/U/", err: errors.New("denied")}}})
	assert.Empty(t, n.leave([]string{"r/B/m"}), "kept already")
	assert.Equal(t, []string{"B", "C"}, n.named["r/inner/legacy.txt"])
	assert.NotContains(t, n.named, "r/B/m", "a key kept in a root isn't said again as named")
	assert.Contains(t, n.named, "r/other")

	err := n.refusal("b", "A", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "s3://b/r/U/: denied")
	assert.Contains(t, err.Error(), "--allow-unreadable")
	assert.NoError(t, n.refusal("b", "A", true), "--allow-unreadable takes it past")
	w.Reset()
	n.print(&w, "b")
	assert.Contains(t, w.String(), "Not read:         the manifest in s3://b/r/U/ can't be read (denied)")

	var none *nestedUploads
	assert.False(t, none.keeps("k"))
	assert.Nil(t, none.keptKeys())
	assert.NoError(t, none.refusal("b", "A", false))
	none.print(&w, "b")
}
