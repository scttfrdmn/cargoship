package cmd

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chainOf2378 is the keys of n versions under prefix p, each with a final
// manifest named final, or none where final is "", as a prune leaves one,
// k chunks under a shard prefix and a file of a direct upload, with an
// upload of another dataset between each two, and the IDs of the versions,
// in order.
func chainOf2378(n, k int, final string) (keys, ids []string) {
	cur := func(id, name string) string { return manifest.UploadsPrefixes("p")[0] + id + "/" + name }
	for i := range n {
		id := fmt.Sprintf("20261214-%016x", 2*i+1)
		other := fmt.Sprintf("20261214-%016x", 2*i+2)
		ids = append(ids, id)
		keys = append(keys, cur(id, "files/a.txt"), cur(other, manifest.ManifestFileNameGZ),
			cur(other, "shard-1/chunk-1.tar.zst"))
		if final != "" {
			keys = append(keys, cur(id, final))
		}
		for j := range k {
			keys = append(keys, cur(id, fmt.Sprintf("shard-1/chunk-%d.tar.zst", j)))
		}
	}
	return keys, ids
}

// TestPrunedVersions_AChainCostsOneListingOfItsTree pins #2378. A cycle that
// diffs against its manifest cache looked for the versions a `dataset prune`
// left without a manifest (#1984) by listing each version's root: one LIST a
// version the dataset reads files from, at every cycle, 37 a cycle on a chain
// of 30 versions against 9 on one of 2. It now lists the uploads tree once,
// from the first version's manifests, which finds every version's that is
// there: 1 LIST for a chain whose objects fit in a page.
func TestPrunedVersions_AChainCostsOneListingOfItsTree(t *testing.T) {
	keys, ids := chainOf2378(30, 2, manifest.ManifestFileNameGZ)
	var lists atomic.Int32
	got, err := prunedVersions(context.Background(), keyLister{keys: keys, lists: &lists}, "b", "p", ids)
	require.NoError(t, err)
	assert.Empty(t, got, "each version holds its manifest")
	assert.Equal(t, int32(1), lists.Load(), "one listing of the uploads tree, not one of each of 30 roots")
}

// TestPrunedVersions_LargeRootsCostNoMoreThanAListingOfEach: where each root
// holds more objects than a page, a listing that runs on through them would
// cost a LIST a page. The listing starts at each version's manifests'
// names instead once a page ends in a version whose manifest it found, so
// it costs at most a LIST a version, as the listing of each root did.
func TestPrunedVersions_LargeRootsCostNoMoreThanAListingOfEach(t *testing.T) {
	keys, ids := chainOf2378(30, 50, manifest.ManifestFileNameGZ)
	var lists atomic.Int32
	got, err := prunedVersions(context.Background(), keyLister{keys: keys, lists: &lists, page: 10}, "b", "p", ids)
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.LessOrEqual(t, lists.Load(), int32(len(ids)), "a page of 10 keys, and 50 chunks a root")
}

// TestPrunedVersions_APrunedRootCostsAListingOfItsManifestsNames pins #2398's
// review: a root with no final manifest was listed on through its chunks,
// which sort after the manifests' names, a LIST a page of them: 151 LISTs
// for 30 pruned versions of 50 chunks at a page of 10, where a listing of
// each root costs 60, and 6 every cycle for a version whose manifest is at
// its pre-#1012 root only and whose current root holds 5,000 chunks, where
// one costs 2. A page that ends in a root past its last final manifest's
// name ends the look at that root.
func TestPrunedVersions_APrunedRootCostsAListingOfItsManifestsNames(t *testing.T) {
	t.Run("30 pruned versions", func(t *testing.T) {
		keys, ids := chainOf2378(30, 50, "")
		var lists atomic.Int32
		got, err := prunedVersions(context.Background(), keyLister{keys: keys, lists: &lists, page: 10}, "b", "p", ids)
		require.NoError(t, err)
		assert.Equal(t, ids, got)
		assert.LessOrEqual(t, lists.Load(), int32(len(ids)+1),
			"a LIST a root of the uploads tree, and one of the pre-#1012 tree, which holds none of them")
	})
	t.Run("a manifest at the pre-#1012 root only", func(t *testing.T) {
		const id = "20261214-0000000000000001"
		lps := manifest.UploadsPrefixes("p")
		keys := []string{lps[1] + id + "/" + manifest.ManifestFileName}
		for j := range 5000 {
			keys = append(keys, fmt.Sprintf("%s%s/shard-%d/chunk-%d.tar.zst", lps[0], id, j%8, j))
		}
		var lists atomic.Int32
		got, err := prunedVersions(context.Background(), keyLister{keys: keys, lists: &lists}, "b", "p", []string{id})
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.Equal(t, int32(2), lists.Load(), "one LIST of each tree, as one of each root")
	})
}

// TestPrunedVersions_FindsWhatAListingOfEachRootFinds holds the listing of the
// tree to #1984's listing of each root (isPruned), over every layout of a
// version's roots a cycle meets, at pages of every size down to one key: a
// manifest at either root or none, a backup a prune keeps of one, chunks,
// a direct upload's files, which sort before the manifests' names, a root
// with nothing, and another dataset's uploads between.
func TestPrunedVersions_FindsWhatAListingOfEachRootFinds(t *testing.T) {
	lps := manifest.UploadsPrefixes("p")
	at := func(tree int, id, name string) string { return lps[tree] + id + "/" + name }
	finals := []string{manifest.ManifestFileNameGZ, manifest.ManifestFileName, manifest.EncryptedManifestFileNameGZ,
		manifest.EncryptedManifestFileName}
	var keys, ids []string
	n := 0
	for _, cur := range append([]string{"", manifest.ManifestFileNameGZ + preCompactBackupSuffix}, finals...) {
		for _, old := range []string{"", manifest.ManifestFileName} {
			for _, data := range []string{"", "shard-1/chunk-1.tar.zst", "files/a.txt", "files/z/" + manifest.ManifestFileNameGZ} {
				for _, oldData := range []string{"", "shard-2/chunk-2.tar.zst"} {
					n++
					id := fmt.Sprintf("20261214-%016x", 2*n)
					ids = append(ids, id)
					for tree, name := range map[int]string{0: cur, 1: old} {
						if name != "" {
							keys = append(keys, at(tree, id, name))
						}
					}
					if data != "" {
						keys = append(keys, at(0, id, data))
					}
					if oldData != "" {
						keys = append(keys, at(1, id, oldData))
					}
					other := fmt.Sprintf("20261214-%016x", 2*n+1)
					keys = append(keys, at(0, other, "shard-1/chunk-1.tar.zst"), at(1, other, manifest.ManifestFileName))
				}
			}
		}
	}
	var want []string
	for _, id := range ids {
		pruned, err := isPruned(context.Background(), keyLister{keys: keys}, "b", "p", id)
		require.NoError(t, err)
		if pruned {
			want = append(want, id)
		}
	}
	require.NotEmpty(t, want)
	require.Less(t, len(want), len(ids))
	for _, page := range []int{0, 1, 2, 3, 7} {
		t.Run(fmt.Sprintf("page %d", page), func(t *testing.T) {
			got, err := prunedVersions(context.Background(), keyLister{keys: keys, page: page}, "b", "p", ids)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
	t.Run("a tree S3 denies is listed root by root", func(t *testing.T) {
		denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		for _, tree := range lps {
			l := keyLister{keys: keys, fail: map[string]error{tree: denied}}
			got, err := prunedVersions(context.Background(), l, "b", "p", ids)
			require.NoError(t, err, tree)
			assert.Equal(t, want, got, tree)
		}
	})
	t.Run("in the order asked", func(t *testing.T) {
		asked := slices.Clone(ids)
		slices.Reverse(asked)
		got, err := prunedVersions(context.Background(), keyLister{keys: keys, page: 2}, "b", "p", asked)
		require.NoError(t, err)
		reversed := slices.Clone(want)
		slices.Reverse(reversed)
		assert.Equal(t, reversed, got)
	})
}

// TestManifestNamesFrom: the listing of a root starts after a name that sorts
// before each of a final manifest's names, so it finds them, and ends at one
// past the last of them, as a chunk's name is.
func TestManifestNamesFrom(t *testing.T) {
	for _, name := range []string{manifest.ManifestFileNameGZ, manifest.ManifestFileName,
		manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName} {
		require.True(t, isFinalManifestName(name))
		assert.Less(t, manifestNamesFrom(), name)
		assert.LessOrEqual(t, name, manifestNamesThrough())
	}
	for _, name := range []string{"shard-1/chunk-1.tar.zst", manifest.ManifestFileNameGZ + preCompactBackupSuffix} {
		assert.Greater(t, name, manifestNamesThrough())
	}
}
