package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestBalanced_AVersionsOwnChunksAreNoEvidence pins #1843's review round 3
// (I1) on rewrittenOrLost's judgement (balancedReplacements shared it until
// #1859 removed it). An
// expired entry is the dataset as of its head, so it names only the chunks a
// file it keeps is in: a version's own chunks whose files a later version
// replaced are unnamed beside a balance's. They are told by the record
// checkRewrites keeps of the version when there is one, and by name when
// there isn't, and only a balance chunk is evidence of a balance.
func TestBalanced_AVersionsOwnChunksAreNoEvidence(t *testing.T) {
	const v1, v2 = "20261206-00000000000000a1", "20261206-00000000000000b2"
	own := "p/uploads/" + v1 + "/"
	chunk := func(id, shard int, upload, name string) manifest.ChunkEntry {
		return manifest.ChunkEntry{ID: id, ShardID: shard, S3Key: "uploads/" + upload + "/" + name}
	}
	// replaced is the entry when v2 replaced every file of v1: it names
	// only v2's chunk, in the shards v2 has.
	replaced := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: v2, Bucket: "b", Prefix: "p",
		Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
		Chunks: []manifest.ChunkEntry{chunk(0, 0, v2, "shard-0/chunk-0.tar.zst")}}
	// kept is the entry when v2 kept a file of v1's chunk-1 and replaced
	// those of its chunk-0 (#1757 round 2): it names v1's chunk-1 only.
	kept := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: v2, Bucket: "b", Prefix: "p",
		Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
		Chunks: []manifest.ChunkEntry{chunk(0, 0, v2, "shard-0/chunk-0.tar.zst"), chunk(1, 1, v1, "shard-1/chunk-1.tar.zst")}}
	tests := []struct {
		name     string
		m        *manifest.Manifest
		lost     []string // relative to v1's root
		unnamed  []string // relative to v1's root
		recorded []string // relative to v1's root; nil: no record
		want     bool
	}{
		{name: "the repro: v1's chunk kept beside the balance's", m: replaced,
			unnamed: []string{"shard-0/chunk-0.tar.zst", "shard-1/chunk-rebalance-1.tar.zst"}, want: true},
		{name: "uncompressed", m: replaced,
			unnamed: []string{"shard-0/chunk-0.tar", "shard-1/chunk-rebalance-1.tar"}, want: true},
		{name: "v1's own chunks and no balance chunk", m: replaced,
			unnamed: []string{"shard-0/chunk-0.tar.zst", "shard-1/chunk-1.tar.zst"}},
		{name: "a balance chunk numbered below a chunk of v1's own", m: replaced,
			unnamed: []string{"shard-0/chunk-7.tar.zst", "shard-1/chunk-rebalance-3.tar.zst"}},
		{name: "a balance chunk in the shard of a chunk of v1's own the entry doesn't name", m: replaced,
			unnamed: []string{"shard-4/chunk-0.tar.zst", "shard-4/chunk-rebalance-1.tar.zst"}, want: true},
		{name: "a balance chunk in a shard nothing of v1 or the entry is in", m: replaced,
			unnamed: []string{"shard-0/chunk-0.tar.zst", "shard-4/chunk-rebalance-1.tar.zst"}},
		{name: "a stray beside the balance's chunk", m: replaced,
			unnamed: []string{".DS_Store", "shard-1/chunk-rebalance-1.tar.zst"}},
		{name: "a chunk named as neither", m: replaced,
			unnamed: []string{"shard-0/chunk-0.tar.gz", "shard-1/chunk-rebalance-1.tar.zst"}},
		{name: "#1757: v1's chunk-0 superseded, its named chunk-1 vacated", m: kept,
			lost:    []string{"shard-1/chunk-1.tar.zst"},
			unnamed: []string{"shard-0/chunk-0.tar.zst", "shard-1/chunk-rebalance-2.tar.zst"}, want: true},
		{name: "#1757: a lost object the entry doesn't name as a chunk", m: kept,
			lost:    []string{"files/x.txt"},
			unnamed: []string{"shard-0/chunk-0.tar.zst", "shard-1/chunk-rebalance-2.tar.zst"}},
		{name: "recorded: v1's chunk is in the record", m: replaced,
			unnamed:  []string{"shard-0/chunk-0.tar.zst", "shard-1/chunk-rebalance-1.tar.zst"},
			recorded: []string{"shard-0/chunk-0.tar.zst", "shard-1/chunk-rebalance-1.tar.zst"}, want: true},
		{name: "recorded: a chunk stored since the record, named as v1's", m: replaced,
			unnamed:  []string{"shard-0/chunk-0.tar.zst", "shard-0/chunk-3.tar.zst", "shard-1/chunk-rebalance-5.tar.zst"},
			recorded: []string{"shard-0/chunk-0.tar.zst", "shard-1/chunk-rebalance-5.tar.zst"}},
		{name: "recorded: the balance chunk it lists is still evidence, at the next expiry", m: kept,
			lost:     []string{"shard-1/chunk-1.tar.zst"},
			unnamed:  []string{"shard-0/chunk-0.tar.zst", "shard-1/chunk-rebalance-2.tar.zst"},
			recorded: []string{"shard-0/chunk-0.tar.zst", "shard-1/chunk-rebalance-2.tar.zst"}, want: true},
	}
	abs := func(rel []string) []string {
		var out []string
		for _, k := range rel {
			out = append(out, own+k)
		}
		return out
	}
	p := &syncParent{bucket: "b", prefix: "p", uploadID: v1}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := p.balanced(tt.m, abs(tt.lost), abs(tt.unnamed), p.supersededChunk(abs(tt.recorded)))
			assert.Equal(t, tt.want, got)
			if hasOwnChunk(p, abs(tt.unnamed)) {
				assert.False(t, p.balanced(tt.m, abs(tt.lost), abs(tt.unnamed), nil),
					"without own, as the head is judged, a chunk of v1's own is suspect")
			}
		})
	}
}

// hasOwnChunk reports whether keys holds a chunk named as an upload's own.
func hasOwnChunk(p *syncParent, keys []string) bool {
	for _, k := range keys {
		if _, _, ok := p.plainChunk(k); ok {
			return true
		}
	}
	return false
}

// TestParsePlainChunkName pins the names supersededChunk takes for a
// version's own chunks: the archiver's shard-N/chunk-M.tar.zst, or .tar.
func TestParsePlainChunkName(t *testing.T) {
	tests := []struct {
		rel       string
		shard, id int
		ok        bool
	}{
		{rel: "shard-2/chunk-17.tar.zst", shard: 2, id: 17, ok: true},
		{rel: "shard-0/chunk-0.tar", ok: true},
		{rel: "shard-1/chunk-rebalance-3.tar.zst"},
		{rel: "shard-1/chunk-3.tar.gz"},
		{rel: "shard-1/chunk-.tar.zst"},
		{rel: "shard-x/chunk-3.tar.zst"},
		{rel: "chunk-3.tar.zst"},
		{rel: "files/shard-1/chunk-3.tar.zst"},
		{rel: "shard-1/sub/chunk-3.tar.zst"},
	}
	for _, tt := range tests {
		shard, id, ok := parsePlainChunkName(tt.rel)
		assert.Equal(t, tt.ok, ok, tt.rel)
		if tt.ok {
			assert.Equal(t, []int{tt.shard, tt.id}, []int{shard, id}, tt.rel)
		}
	}
}

// TestRewriteRecords: what checkRewrites recorded of each version, by
// upload ID, for the judgement of its own chunks (#1843 review round 3) and
// of a manifest written over its record since (#1859). None without a cache,
// or a record, or with one that can't be used.
func TestRewriteRecords(t *testing.T) {
	dir := t.TempDir()
	store, err := manifestcache.NewStore(dir)
	require.NoError(t, err)
	p := syncRunParams{bucket: "b", prefix: "p", sourcePath: "/src", writerID: "w1", manifestCache: store}
	assert.Empty(t, rewriteRecords(p), "nothing recorded")
	assert.Empty(t, rewriteRecords(syncRunParams{bucket: "b", prefix: "p"}), "no cache")

	objs := []string{"p/uploads/a1/shard-0/chunk-0.tar.zst", "p/uploads/a1/shard-1/chunk-rebalance-1.tar.zst"}
	listed := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	manifests := map[string]string{"p/uploads/a1/manifest.json.gz": `"m1"`}
	require.NoError(t, store.SaveRewrites(cacheKeyFor(p), []manifestcache.Rewrite{
		{UploadID: "a1", At: time.Now(), Objects: objs, Listed: listed, Manifests: manifests},
		{UploadID: "b2", At: time.Now(), Objects: []string{"p/uploads/b2/shard-0/chunk-0.tar.zst"}},
	}))
	got := rewriteRecords(p)
	assert.Equal(t, objs, got["a1"].Objects)
	assert.True(t, listed.Equal(got["a1"].Listed))
	assert.Equal(t, manifests, got["a1"].Manifests, "the record keeps the manifests it listed")
	assert.Empty(t, got["b2"].Manifests)
	assert.Equal(t, map[string][]string{"a1": objs, "b2": {"p/uploads/b2/shard-0/chunk-0.tar.zst"}}, recordedObjects(got))
	other := p
	other.writerID = "w2"
	assert.Empty(t, rewriteRecords(other), "another writer's record")
}
