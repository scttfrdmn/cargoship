package cmd

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// Upload IDs of the containment tests (#2735): own is the upload the command
// removes, other another upload of the prefix.
const (
	own2735   = "20261223-0000aaaa0000aaaa"
	other2735 = "20261223-1111bbbb1111bbbb"
)

// place2735 is a row's expected placement: "own", "root" (in another
// upload's root under a name no manifest object has), "manifest" (another
// upload's manifest object) or "none".
type place2735 string

// placeKeyCases2735 are each form of key a manifest names, under the prefix
// each is read under, and where it lies (#2735): the data key, its legacy
// slashed twin, a chunk's prior key, a copy under the prefix cleaned, and
// another upload's objects.
var placeKeyCases2735 = []struct {
	name, prefix, key string
	want              place2735
	id, root, inName  string // for "root" and "manifest"
	// keyOnly is set for a key no entry of a manifest under prefix names:
	// a manifest's keys are under its prefix, and another upload's under
	// the prefix cleaned is read under the prefix as typed (#2088 review,
	// H1).
	keyOnly bool
}{
	{name: "its data key", prefix: "p", key: "p/uploads/" + own2735 + "/files/a.txt", want: "own"},
	{name: "its chunk", prefix: "p", key: "p/uploads/" + own2735 + "/shard-0/chunk-0.tar.zst", want: "own"},
	{name: "its data key's legacy slashed twin", prefix: "p", key: "p//uploads/" + own2735 + "/files/a.txt", want: "own"},
	{name: "its manifest", prefix: "p", key: "p/uploads/" + own2735 + "/" + manifest.ManifestFileNameGZ, want: "own"},
	{name: "its copy under the prefix cleaned", prefix: "x//y", key: "x/y/uploads/" + own2735 + "/files/f0.txt",
		want: "own"},
	{name: "another upload's data", prefix: "p", key: "p/uploads/" + other2735 + "/files/a.txt", want: "root",
		id: other2735, root: "p/uploads/" + other2735 + "/", inName: "files/a.txt"},
	{name: "another upload's data, its legacy slashed twin", prefix: "p",
		key: "p//uploads/" + other2735 + "/files/a.txt", want: "root",
		id: other2735, root: "p//uploads/" + other2735 + "/", inName: "files/a.txt"},
	{name: "a chunk's prior key in another upload's root", prefix: "p",
		key: "p/uploads/" + other2735 + "/shard-0/chunk-rebalance-0.tar.zst", want: "root",
		id: other2735, root: "p/uploads/" + other2735 + "/", inName: "shard-0/chunk-rebalance-0.tar.zst"},
	{name: "another upload's manifest", prefix: "p", key: "p/uploads/" + other2735 + "/" + manifest.ManifestFileNameGZ,
		want: "manifest", id: other2735, root: "p/uploads/" + other2735 + "/", inName: manifest.ManifestFileNameGZ},
	{name: "another upload's encrypted manifest", prefix: "p",
		key: "p/uploads/" + other2735 + "/" + manifest.EncryptedManifestFileNameGZ, want: "manifest",
		id: other2735, root: "p/uploads/" + other2735 + "/", inName: manifest.EncryptedManifestFileNameGZ},
	{name: "another upload's partial manifest", prefix: "p",
		key: "p/uploads/" + other2735 + "/" + manifest.PartialManifestFileNameGZ, want: "manifest",
		id: other2735, root: "p/uploads/" + other2735 + "/", inName: manifest.PartialManifestFileNameGZ},
	{name: "another upload's data at the bucket root", prefix: "", key: "uploads/" + other2735 + "/files/a.txt",
		want: "root", id: other2735, root: "uploads/" + other2735 + "/", inName: "files/a.txt"},
	{name: "a chunk's prior key outside the uploads/ trees", prefix: "p",
		key: "p/" + other2735 + "/shard-0/chunk-rebalance-0.tar.zst", want: "none"},
	{name: "another upload's key under the prefix cleaned", prefix: "x//y",
		key: "x/y/uploads/" + other2735 + "/files/f0.txt", want: "none", keyOnly: true},
	{name: "the uploads/ tree, at no upload", prefix: "p", key: "p/uploads/keep.txt", want: "none"},
	{name: "a nested dataset's upload root", prefix: "p", key: "p/q/uploads/" + other2735 + "/files/a.txt",
		want: "none"},
	{name: "a rooted upload's root", prefix: "p", key: "/p/uploads/" + other2735 + "/files/a.txt", want: "none"},
	{name: "in no upload's root", prefix: "p", key: "p/notes/keep.txt", want: "none"},
	{name: "outside the prefix", prefix: "p", key: "q/uploads/" + other2735 + "/files/a.txt", want: "none",
		keyOnly: true},
}

// ownRoots2735 are the roots of upload own2735 under prefix: its
// uploads/<id>/ in both forms, and under a prefix with // in it, its root
// under the prefix cleaned, where a direct upload before v0.52.0 stored its
// files.
func ownRoots2735(prefix string) []string {
	roots := uploadRoots(prefix, own2735)
	if c := manifest.CleanedPrefix(prefix); c != "" {
		roots = append(roots, manifest.UploadsPrefix(c)+own2735+"/")
	}
	return roots
}

// TestPlaceKey pins the one rule dataset prune and delete place a data
// object by (#2735): under the roots of the uploads the command removes; in
// the root of another upload in the prefix's uploads/ trees, with its ID,
// or as its manifest object; or in neither.
func TestPlaceKey(t *testing.T) {
	for _, c := range placeKeyCases2735 {
		t.Run(c.name, func(t *testing.T) {
			got := placeKey(ownRoots2735(c.prefix), manifest.UploadsPrefixes(c.prefix), c.key)
			switch c.want {
			case "own":
				assert.Equal(t, keyPlace{own: true}, got)
			case "none":
				assert.Equal(t, keyPlace{}, got)
				assert.False(t, got.inRoot())
				assert.False(t, got.manifestObject())
			default:
				assert.Equal(t, keyPlace{id: c.id, root: c.root, name: c.inName}, got)
				assert.Equal(t, c.want == "root", got.inRoot())
				assert.Equal(t, c.want == "manifest", got.manifestObject())
			}
		})
	}
	t.Run("a rooted upload's root, in a rooted delete's trees", func(t *testing.T) {
		key := "/p/uploads/" + other2735 + "/files/a.txt"
		trees := append(manifest.UploadsPrefixes("p"), "/p/uploads/")
		assert.Equal(t, keyPlace{id: other2735, root: "/p/uploads/" + other2735 + "/", name: "files/a.txt"},
			placeKey(uploadRoots("p", own2735), trees, key))
	})
	t.Run("a root the command removes, in its trees", func(t *testing.T) {
		key := "p/uploads/" + other2735 + "/files/a.txt"
		assert.Equal(t, keyPlace{own: true}, placeKey(uploadRoots("p", other2735), manifest.UploadsPrefixes("p"), key),
			"own wins")
	})
}

// TestContainment_PruneAndDeletePlaceAlike pins that dataset prune
// (prunedOutside) and delete (containedKeys) place each form of key as
// placeKey does (#2735): a manifest of upload own2735 that names the key, the
// version a prune removes or the upload a delete removes, is judged the
// same. Where each goes from there is its command's: --allow-outside-objects
// is what takes one in no upload's root, in both.
func TestContainment_PruneAndDeletePlaceAlike(t *testing.T) {
	for _, c := range placeKeyCases2735 {
		if c.keyOnly {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			recorded := c.prefix
			if c.key[0] == '/' {
				recorded = "/" + c.prefix
			}
			m := direct2662(t, recorded, own2735, c.key)
			require.Equal(t, c.key, manifest.NewObjectKeys(m, m.Prefix).Key(c.key), "the entry names %s", c.key)

			plan := &manifest.PrunePlan{Prune: []*manifest.Manifest{m}, KeepObjectKeys: map[string]bool{}}
			outside := prunedOutside(c.prefix, plan)
			i := slices.IndexFunc(outside, func(o prunedObject) bool { return o.key == c.key })

			cont := containedKeys(m, c.prefix, own2735, nil)
			in := func(groups [][]string) bool {
				return slices.ContainsFunc(groups, func(g []string) bool { return g[0] == c.key })
			}
			switch c.want {
			case "own":
				assert.Equal(t, -1, i, "prune: in a root it removes")
				assert.Contains(t, cont.own, c.key, "delete: in a root it removes")
			case "root":
				require.GreaterOrEqual(t, i, 0, "prune: outside the roots it removes")
				assert.Equal(t, c.id, outside[i].root, "prune: in upload %s's root", c.id)
				assert.False(t, outside[i].manifestObject)
				assert.True(t, in(cont.merged), "delete: in another upload's root, taken only once that upload is gone")
			case "manifest":
				require.GreaterOrEqual(t, i, 0, "prune: outside the roots it removes")
				assert.Empty(t, outside[i].root)
				assert.True(t, outside[i].manifestObject, "prune: another upload's manifest")
				assert.True(t, in(cont.outside), "delete: outside, refused unless that root's upload is gone")
			case "none":
				require.GreaterOrEqual(t, i, 0, "prune: outside the roots it removes")
				assert.Empty(t, outside[i].root, "prune: in no root of the prefix's uploads/ trees")
				assert.False(t, outside[i].manifestObject)
				assert.True(t, in(cont.outside) || slices.Contains(cont.kept, c.key),
					"delete: outside, or kept as an upload's own object under the prefix cleaned")
			}
		})
	}
}
