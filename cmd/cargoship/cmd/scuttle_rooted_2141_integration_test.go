//go:build integration

package cmd

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScuttle_RefusesWhileARootedRootHoldsAnUploadsData pins #2141 (c)
// against the emulator, in a versioned bucket, which keeps "/k" and "k"
// apart (#2142). Upload V's manifest at p/uploads/<id>/ records "/p", and
// its data is under /p/uploads/<id>/, as a v0.44.0–v0.51.1 resume of a
// state a release before v0.44.0 saved for s3://b//p leaves it
// (rootUpload). A scuttle of p deleted the manifest, left the data billed
// with nothing naming it, closed the entry whole, and exited 0. It refuses
// now, in a dry run too, naming the root and the objects there, and deletes
// nothing. Once that root is scuttled first, as the refusal says, the
// scuttle of p goes on.
func TestScuttle_RefusesWhileARootedRootHoldsAnUploadsData(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	prefix := fmt.Sprintf("scuttle-rooted-2141-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10), "b/c.txt": strings.Repeat("c", 32<<10)})
	id := e.uploadedIDWith(t, src, prefix, "--project", "p")
	rooted := e.rootUpload(t, prefix, id)
	manifests := e.keysUnder(t, prefix, id)
	require.NotEmpty(t, manifests)
	root := "/" + prefix + "/uploads/" + id + "/"

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewScuttleCmd(), append([]string{"--bucket", e.bucket, "--prefix", prefix, "--region", testRegion},
			args...)...)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Contains(t, err.Error(), fmt.Sprintf("upload %s, whose manifest records the prefix %q", id, "/"+prefix), args)
		assert.Contains(t, err.Error(), "objects of it are under s3://"+e.bucket+"/"+root+" (", args)
		for _, k := range rooted {
			assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+k, "%v: it names the objects", args)
		}
		assert.Contains(t, err.Error(), "Nothing was deleted", args)
		assert.Contains(t, err.Error(), "cargoship scuttle --bucket "+e.bucket+" --prefix "+root, args)
		assert.Equal(t, manifests, e.keysUnder(t, prefix, id), "%v: its manifest is kept", args)
		assert.ElementsMatch(t, rooted, e.keys(t, strings.TrimSuffix(root, "/")), "%v: and its data", args)
		assert.Len(t, openEntriesOf(t, id), 1, "%v: its entry stays open", args)
	}

	out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", root, "--force", "--region", testRegion)
	require.NoError(t, err, "the scuttle of the rooted root:\n%s", out)
	assert.Empty(t, e.keys(t, strings.TrimSuffix(root, "/")))
	out, err = runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", prefix, "--force", "--region", testRegion)
	require.NoError(t, err, "then the scuttle of the prefix:\n%s", out)
	assert.Empty(t, e.keysUnder(t, prefix, id))
}
