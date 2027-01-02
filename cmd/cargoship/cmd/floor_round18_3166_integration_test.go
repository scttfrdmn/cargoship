//go:build integration

package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_NamesNoDeleteOfANestedRootBesideAFileAKeptVersionReads pins
// #3166 review round 18, rule K': past a nested manifest it doesn't judge,
// a prune names no deletion of any kind. A direct version's tree that holds
// site/uploads/x/manifest.partial.json.gz and site/uploads/x/files/f.txt
// stores both in its files/, and the next version, which the prune keeps,
// reads f.txt there. Round 17 judged the root an interrupted upload's by the
// names of its manifest.* objects alone, and named `cargoship delete
// --allow-unreadable` of it, which deletes every object under the root,
// f.txt too, and loses it from the kept version. The prune refuses now,
// names no delete, and f.txt, and the kept version, are intact.
func TestPrune_NamesNoDeleteOfANestedRootBesideAFileAKeptVersionReads(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "r18beside"
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 3166 r18 a\n",
		"site/uploads/x/manifest.partial.json.gz": "cargoship-test 3166 r18: a file of the tree, not gzip",
		"site/uploads/x/files/f.txt":              "cargoship-test 3166 r18 f, which the kept version reads\n",
		"site/uploads/x/files/g.txt":              "cargoship-test 3166 r18 g\n",
	})
	require.NoError(t, e.sync(t, src, prefix)) // a small tree: direct
	touchFile(t, src, "site/uploads/x/files/g.txt", "cargoship-test 3166 r18 g, changed\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := e.versions2662(t, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0], vs[1]
	require.True(t, v1.IsDirectUpload(), "v1 stores its tree under files/")
	root := prefix + "/uploads/" + v1.UploadID + "/files/site/uploads/x/"
	f := root + "files/f.txt"
	g := root + "files/g.txt"
	// v2 stores only the changed g.txt, and builds on v1 for the rest: it
	// reads f.txt where v1 stored it, in the root, and the prune deletes
	// v1's g.txt there.
	own := func(m *manifest.Manifest) map[string]bool {
		keys := map[string]bool{}
		namedKeysOf(m, prefix, func(k string) { keys[k] = true })
		return keys
	}
	require.True(t, own(v1)[f] && own(v1)[g], "v1 stores f.txt and g.txt in the root")
	require.False(t, own(v2)[f], "v2 reads v1's f.txt")
	before := e.keys(t, prefix)
	require.Contains(t, before, f)
	require.Contains(t, before, root+"manifest.partial.json.gz")

	for _, args := range [][]string{nil, {"--dry-run", "--" + allowNestedUploadsFlag}, {"--" + allowNestedUploadsFlag}} {
		stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1, args...)
		t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
		require.Error(t, err, "%v", args)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		msg := err.Error()
		t.Log(msg)
		assert.Contains(t, msg, "refusing to prune dataset "+v2.DatasetID+", so nothing was changed", "%v", args)
		assert.Contains(t, msg, "s3://"+e.bucket+"/"+root, "%v: it names the nested root", args)
		assert.NotContains(t, msg, "cargoship delete", "%v: no delete of the root is named", args)
		assert.NotContains(t, msg, "delete-object", "%v", args)
		if args != nil {
			assert.Contains(t, msg, "; "+nestedNotJudgedUpgrade+nestedPruneCantPass, "%v", args)
			floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", nestedPruneCantPass)
			noRemovalByHand3166(t, msg, stdout, stderr)
		}
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing is changed", args)
	}
	assert.Contains(t, e.keys(t, prefix), f, "f.txt, which the kept version reads, is intact")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID
	vout, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	assert.NoError(t, err, "the kept version still verifies:\n%s", vout)

	// The root's delete would have lost f.txt from the kept version.
	e.deleteKeys(t, f)
	vout, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	assert.Error(t, err, "the kept version reads f.txt:\n%s", vout)
}
