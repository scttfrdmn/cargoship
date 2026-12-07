package cmd

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestLostCachedParent: a cached parent was rewritten since its writer
// cached it when data objects the cache names are gone and others it doesn't
// name are stored under the parent's own root, as `balance --execute` leaves
// it, and the cycle builds on it. An interrupted delete only removes objects,
// so missing data with nothing in its place is still #1638's lost data
// (#1751).
func TestLostCachedParent(t *testing.T) {
	const parent = "20261206-00000000000000b2"
	own := "p/uploads/" + parent + "/"
	chunk0, chunk1 := "shard-0/chunk-0.tar.zst", "shard-1/chunk-1.tar.zst"
	tests := []struct {
		name    string
		cached  []string // chunk keys the cached manifest names, relative to the parent's root
		direct  []string // its direct upload's file keys, relative to the parent's root
		listed  []string // keys under p/
		unnamed []string // nil: not rewritten
		intact  bool     // checkData finds nothing gone
		// noneUnnamed: every object stored is one the cache names, at one of
		// the keys a read finds it at.
		noneUnnamed bool
	}{
		{name: "balanced: a cached chunk vacated, new ones stored", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + "shard-2/chunk-rebalance-3.tar.zst", own + "shard-3/chunk-rebalance-4.tar.zst",
				own + manifest.ManifestFileNameGZ},
			unnamed: []string{own + "shard-2/chunk-rebalance-3.tar.zst", own + "shard-3/chunk-rebalance-4.tar.zst"}},
		{name: "an interrupted delete: chunks gone, nothing in their place", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + manifest.ManifestFileNameGZ}},
		{name: "manifest objects aren't data", cached: []string{chunk0},
			listed: []string{own + manifest.ManifestFileNameGZ, own + manifest.PartialManifestFileNameGZ,
				own + manifest.EncryptedManifestFileNameGZ, "p//uploads/" + parent + "/" + manifest.ManifestFileNameGZ}},
		{name: "a named chunk at its pre-#1012 key isn't unnamed", cached: []string{chunk0, chunk1},
			listed: []string{"p//uploads/" + parent + "/" + chunk1, own + manifest.ManifestFileNameGZ}, noneUnnamed: true},
		// #1758 round 4, nit 3: a kept chunk at its legacy key is named, so
		// it doesn't spoil a balance's shape.
		{name: "balanced, with a kept chunk at its pre-#1012 key", cached: []string{chunk0, chunk1},
			listed: []string{"p//uploads/" + parent + "/" + chunk1, own + "shard-2/chunk-rebalance-3.tar.zst",
				own + manifest.ManifestFileNameGZ},
			unnamed: []string{own + "shard-2/chunk-rebalance-3.tar.zst"}},
		// A balance whose manifest write failed leaves its new chunks, and the
		// manifest it didn't replace still has all of its own.
		{name: "nothing gone is nothing rewritten", cached: []string{chunk0},
			listed: []string{own + chunk0, own + "shard-1/chunk-rebalance-1.tar.zst", own + manifest.ManifestFileNameGZ},
			intact: true},
		{name: "balanced, uncompressed", cached: []string{chunk0, chunk1},
			listed:  []string{own + chunk1, own + "shard-2/chunk-rebalance-3.tar", own + manifest.ManifestFileNameGZ},
			unnamed: []string{own + "shard-2/chunk-rebalance-3.tar"}},
		{name: "balanced, at the pre-#1012 root", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, "p//uploads/" + parent + "/shard-2/chunk-rebalance-3.tar.zst",
				own + manifest.ManifestFileNameGZ},
			unnamed: []string{"p//uploads/" + parent + "/shard-2/chunk-rebalance-3.tar.zst"}},
		// #1758 round 3, item 5: lost data beside any unnamed object was
		// called a rewrite. A balance vacates only chunks, and stores only
		// chunk-rebalance-N chunks in their place, so anything else is lost.
		{name: "a direct upload's file lost next to a stray object", direct: []string{"files/a.txt", "files/b.txt"},
			listed: []string{own + "files/b.txt", own + ".DS_Store", own + manifest.ManifestFileNameGZ}},
		{name: "a chunk lost next to a stray object", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + ".DS_Store", own + manifest.ManifestFileNameGZ}},
		{name: "a chunk lost next to a folder marker", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + "shard-0/", own + manifest.ManifestFileNameGZ}},
		{name: "a chunk lost next to a chunk not under a balance's name", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + "shard-2/chunk-7.tar.zst", own + manifest.ManifestFileNameGZ}},
		// #1843 review round 3: a version's own chunks the dataset no longer
		// names are tolerated beside a balance's only in an expired entry's
		// chain. The head's writer named every chunk it stored, so one named
		// as its own, unnamed, is still suspect beside a balance's.
		{name: "a chunk lost next to a balance's and a chunk named as the head's own", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + "shard-2/chunk-7.tar.zst", own + "shard-3/chunk-rebalance-9.tar.zst",
				own + manifest.ManifestFileNameGZ}},
		{name: "a chunk lost next to a balance's chunk with another extension", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + "shard-2/chunk-rebalance-3.tar.gz", own + manifest.ManifestFileNameGZ}},
		{name: "a balance's chunk beside a stray object", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + "shard-2/chunk-rebalance-3.tar.zst", own + ".DS_Store",
				own + manifest.ManifestFileNameGZ}},
		// #1758 round 4, item 2: a balance numbers its chunks above every
		// chunk of the version, and puts them in the version's shards.
		{name: "the reviewer's example, a lost chunk-0 beside chunk-rebalance-0 in shard-9", cached: []string{chunk0},
			listed: []string{own + "shard-9/chunk-rebalance-0.tar", own + manifest.ManifestFileNameGZ}},
		{name: "a chunk lost next to a balance name in none of the version's shards", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + "shard-9/chunk-rebalance-5.tar.zst", own + manifest.ManifestFileNameGZ}},
		{name: "a chunk lost next to a balance name numbered as a cached chunk", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + "shard-2/chunk-rebalance-1.tar.zst", own + manifest.ManifestFileNameGZ}},
		{name: "a chunk lost next to a balance name numbered below a cached chunk", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + "shard-2/chunk-rebalance-0.tar.zst", own + manifest.ManifestFileNameGZ}},
		{name: "a chunk lost next to one good balance chunk and one in no shard", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + "shard-2/chunk-rebalance-3.tar.zst", own + "shard-4/chunk-rebalance-4.tar.zst",
				own + manifest.ManifestFileNameGZ}},
		{name: "a chunk lost next to a balance name whose number doesn't fit an int", cached: []string{chunk0, chunk1},
			listed: []string{own + chunk1, own + "shard-2/chunk-rebalance-99999999999999999999.tar.zst", own + manifest.ManifestFileNameGZ}},
		{name: "a direct file lost next to a balance's chunk", cached: []string{chunk0}, direct: []string{"files/a.txt"},
			listed: []string{own + chunk0, own + "shard-2/chunk-rebalance-3.tar", own + manifest.ManifestFileNameGZ}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: parent, Bucket: "b", Prefix: "p",
				Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}, {ID: 2}, {ID: 3}}}
			for i, k := range tt.cached {
				key := "uploads/" + parent + "/" + k
				m.Chunks = append(m.Chunks, manifest.ChunkEntry{ID: i, S3Key: key, ShardID: i})
				m.Files = append(m.Files, manifest.FileEntry{Path: k + ".txt", S3Key: key, ChunkID: i})
			}
			for _, k := range tt.direct {
				m.Files = append(m.Files, manifest.FileEntry{Path: k, S3Key: "uploads/" + parent + "/" + k})
			}
			p := &syncParent{bucket: "b", prefix: "p", uploadID: parent, objects: map[string]string{}}
			for _, k := range tt.listed {
				p.objects[k] = `"etag"`
			}
			var lost *parentDataLostError
			if !errors.As(p.checkData(m), &lost) {
				assert.True(t, tt.intact, "checkData: %v", p.checkData(m))
				return
			}
			require.False(t, tt.intact, "checkData finds %v gone", lost.lost)
			if tt.noneUnnamed {
				assert.Empty(t, p.unnamedData(m))
			}
			cp := lostCachedParent(p, m, lost)
			if tt.unnamed == nil {
				assert.True(t, cp.gone, "#1638's lost data")
				assert.Nil(t, cp.parent)
				assert.Contains(t, cp.warning, "missing")
				assert.NotContains(t, cp.warning, "rewritten")
				return
			}
			assert.False(t, cp.gone, "a rewritten version is built on")
			assert.Same(t, p, cp.parent, "and checked again before the write (#1506)")
			assert.Equal(t, tt.unnamed, p.unnamedData(m))
			warning := cp.warning
			assert.Contains(t, warning, parent)
			assert.Contains(t, warning, "was rewritten since this writer cached it")
			assert.Contains(t, warning, own+chunk0, "it names a chunk the cache names that is gone")
			assert.Contains(t, warning, tt.unnamed[0], "and one stored in its place")
			assert.NotContains(t, warning, "delete", "nothing says a delete removed them")
		})
	}
}

// TestBalanceChunkName: the names `cargoship balance --execute` gives the
// chunks it stores (pipeline.executeRebalancing), and nothing else, with
// their shard and chunk ID (#1758 review, round 4).
func TestBalanceChunkName(t *testing.T) {
	for rel, want := range map[string][2]int{
		"shard-2/chunk-rebalance-3.tar.zst": {2, 3},
		"shard-12/chunk-rebalance-140.tar":  {12, 140},
		"shard-0/chunk-rebalance-0.tar":     {0, 0},
	} {
		shard, id, ok := parseBalanceChunkName(rel)
		assert.True(t, ok, rel)
		assert.Equal(t, want, [2]int{shard, id}, rel)
	}
	for rel, want := range map[string]bool{
		"shard-2/chunk-3.tar.zst":                          false,
		"shard-2/chunk-rebalance-3.tar.gz":                 false,
		"shard-2/chunk-rebalance-.tar.zst":                 false,
		"shard-2/chunk-rebalance-3x.tar.zst":               false,
		"shard-/chunk-rebalance-3.tar.zst":                 false,
		"shard-a/chunk-rebalance-3.tar.zst":                false,
		"chunk-rebalance-3.tar.zst":                        false,
		"x/shard-2/chunk-rebalance-3.tar.zst":              false,
		"shard-2/chunk-rebalance-3.tar.zst/x":              false,
		"shard-2/sub/chunk-rebalance-3.tar":                false,
		".DS_Store":                                        false,
		"shard-0/":                                         false,
		"files/shard-2/chunk-rebalance-3.tar":              false,
		"shard-2/chunk-rebalance-3.tar.zst.gz":             false,
		"shard-2/chunk-rebalance-99999999999999999999.tar": false,
		"shard-99999999999999999999/chunk-rebalance-3.tar": false,
		// #1802: strconv.Atoi alone takes a sign.
		"shard-2/chunk-rebalance-+9.tar.zst": false,
		"shard-+2/chunk-rebalance-9.tar.zst": false,
		"shard-2/chunk-rebalance--9.tar.zst": false,
	} {
		_, _, ok := parseBalanceChunkName(rel)
		assert.Equal(t, want, ok, rel)
	}
}

// TestParentDataLostError_NamesEveryCause: the version's own data objects
// are gone, after an interrupted delete or a removal outside CargoShip, and
// the advice to finish a delete is conditional on there having been one
// (#1751).
func TestParentDataLostError_NamesEveryCause(t *testing.T) {
	e := &parentDataLostError{bucket: "b", prefix: "p", uploadID: "20261206-00000000000000b2",
		lost: []string{"p/uploads/20261206-00000000000000b2/shard-0/chunk-0.tar.zst"}, named: 2}
	for name, msg := range map[string]string{"error": e.Error(), "cache warning": e.cacheWarning()} {
		assert.Contains(t, msg, "outside CargoShip", name)
		assert.Contains(t, msg, "If a delete of upload 20261206-00000000000000b2 was interrupted, finish it with "+
			"`cargoship delete s3://b/p/uploads/20261206-00000000000000b2`", name)
		require.False(t, strings.Contains(msg, "as a `cargoship delete` interrupted before it removed the manifest leaves it"),
			"%s still names an interrupted delete as the only cause: %s", name, msg)
	}
}

// TestBalanced_OnlyTheParentsChunksNumberIt pins nit 4 of #1758's round-5
// review. A cached manifest is the whole dataset, so it names an ancestor's
// chunks beside the parent's. A balance of the parent numbers its chunks
// above the parent's own and puts them in the parent's shards, so only the
// parent's chunks (owns) set the ID a balance chunk must be above, and the
// shards it may be in. Here the ancestor's chunks are numbered above the
// parent's, in a shard the parent doesn't have.
func TestBalanced_OnlyTheParentsChunksNumberIt(t *testing.T) {
	const parent, anc = "20261206-00000000000000b2", "20261206-00000000000000a1"
	own := "p/uploads/" + parent + "/"
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: parent, Bucket: "b", Prefix: "p",
		Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}}}
	for i := range 2 {
		m.Chunks = append(m.Chunks, manifest.ChunkEntry{ID: i, ShardID: i,
			S3Key: "uploads/" + parent + "/shard-" + strconv.Itoa(i) + "/chunk-" + strconv.Itoa(i) + ".tar.zst"})
	}
	for i := range 8 {
		m.Chunks = append(m.Chunks, manifest.ChunkEntry{ID: i, ShardID: 5,
			S3Key: "uploads/" + anc + "/shard-5/chunk-" + strconv.Itoa(i) + ".tar.zst"})
	}
	p := &syncParent{bucket: "b", prefix: "p", uploadID: parent}
	lost := []string{own + "shard-0/chunk-0.tar.zst"}
	assert.True(t, p.balanced(m, lost, []string{own + "shard-1/chunk-rebalance-2.tar.zst"}, nil),
		"numbered above the parent's chunks: the ancestor's chunk-7 doesn't count")
	assert.False(t, p.balanced(m, lost, []string{own + "shard-5/chunk-rebalance-9.tar.zst"}, nil),
		"in a shard only the ancestor's chunks are in")
}
