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
	cur := func(id, name string) string { return manifest.UploadsPrefix("p") + id + "/" + name }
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
// each root costs 60. A page that ends in a root past its last final
// manifest's name ends the look at that root.
func TestPrunedVersions_APrunedRootCostsAListingOfItsManifestsNames(t *testing.T) {
	t.Run("30 pruned versions", func(t *testing.T) {
		keys, ids := chainOf2378(30, 50, "")
		var lists atomic.Int32
		got, err := prunedVersions(context.Background(), keyLister{keys: keys, lists: &lists, page: 10}, "b", "p", ids)
		require.NoError(t, err)
		assert.Equal(t, ids, got)
		assert.LessOrEqual(t, lists.Load(), int32(len(ids)), "a LIST a root of the uploads tree")
	})
}

// TestPrunedVersions_FindsWhatAListingOfEachRootFinds holds the listing of the
// tree to #1984's listing of each root (isPruned), over every layout of a
// version's root a cycle meets, at pages of every size down to one key: a
// manifest or none, a backup a prune keeps of one, chunks, a direct upload's
// files, which sort before the manifests' names, a root with nothing, and
// another dataset's uploads between.
func TestPrunedVersions_FindsWhatAListingOfEachRootFinds(t *testing.T) {
	tree := manifest.UploadsPrefix("p")
	at := func(id, name string) string { return tree + id + "/" + name }
	finals := []string{manifest.ManifestFileNameGZ, manifest.ManifestFileName, manifest.EncryptedManifestFileNameGZ,
		manifest.EncryptedManifestFileName}
	var keys, ids []string
	n := 0
	for _, name := range append([]string{"", manifest.ManifestFileNameGZ + preCompactBackupSuffix}, finals...) {
		for _, data := range []string{"", "shard-1/chunk-1.tar.zst", "files/a.txt", "files/z/" + manifest.ManifestFileNameGZ} {
			n++
			id := fmt.Sprintf("20261214-%016x", 2*n)
			ids = append(ids, id)
			if name != "" {
				keys = append(keys, at(id, name))
			}
			if data != "" {
				keys = append(keys, at(id, data))
			}
			other := fmt.Sprintf("20261214-%016x", 2*n+1)
			keys = append(keys, at(other, "shard-1/chunk-1.tar.zst"), at(other, manifest.ManifestFileName))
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
		l := keyLister{keys: keys, fail: map[string]error{tree: denied}}
		got, err := prunedVersions(context.Background(), l, "b", "p", ids)
		require.NoError(t, err)
		assert.Equal(t, want, got)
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
