package manifest

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIsRebalanceChunkKey pins how a manifest's chunk key names a chunk
// balance wrote (#1940): uploads/<id>/shard-<n>/chunk-rebalance-<m>.tar.zst,
// or .tar uncompressed, relative to the manifest's prefix, in each form a
// writer records a chunk key in or a read re-roots it to (RelocateUploadID),
// and nothing else: not a direct upload's file whose own path has that shape,
// as a backup of a local mirror of a CargoShip bucket has (#1966 review, L1).
func TestIsRebalanceChunkKey(t *testing.T) {
	for _, tc := range []struct {
		prefix, key string
		want        bool
	}{
		{"p", "uploads/A/shard-0/chunk-rebalance-12.tar.zst", true},
		{"p", "uploads/A/shard-3/chunk-rebalance-7.tar", true},
		{"p", "p/uploads/B/shard-0/chunk-rebalance-12.tar.zst", true},
		{"p", "/uploads/A/shard-0/chunk-rebalance-12.tar.zst", true},
		{"p", "bkt/p/uploads/B/shard-0/chunk-rebalance-12.tar.zst", true},
		{"p", "http://127.0.0.1:9000/bkt/p/uploads/A/shard-1/chunk-rebalance-4.tar", true},
		{"p/", "uploads/A/shard-0/chunk-rebalance-12.tar.zst", true},
		{"", "uploads/A/shard-0/chunk-rebalance-12.tar.zst", true},
		{"", "/uploads/A/shard-0/chunk-rebalance-12.tar.zst", true},
		{"uploads", "uploads/A/shard-0/chunk-rebalance-12.tar.zst", true},
		{"p", "uploads/A/shard-0/chunk-12.tar.zst", false},
		{"p", "uploads/A/shard-0/chunk-rebalance-.tar.zst", false},
		{"p", "uploads/A/shard-0/chunk-rebalance-1a.tar.zst", false},
		{"p", "uploads/A/shard-0/chunk-rebalance-1.zip", false},
		{"p", "uploads/A/shard-x/chunk-rebalance-1.tar", false},
		{"p", "uploads//shard-0/chunk-rebalance-1.tar", false},
		{"p", "uploads/A/files/chunk-rebalance-1.tar", false},
		{"p", "p/data/shard-0/chunk-rebalance-1.tar", false},
		{"p", "chunk-rebalance-1.tar", false},
		{"p", "", false},
		// A direct upload's files: a mirror of a CargoShip bucket, backed up.
		{"p", "p/uploads/U1/files/mirror/uploads/x/shard-1/chunk-rebalance-2.tar", false},
		{"p", "uploads/U1/files/mirror/uploads/x/shard-1/chunk-rebalance-2.tar", false},
		{"", "uploads/U1/files/uploads/x/shard-1/chunk-rebalance-2.tar", false},
		{"p", "p/mirror/uploads/x/shard-1/chunk-rebalance-2.tar", false},
		// Under another prefix than the manifest's.
		{"p", "q/uploads/A/shard-0/chunk-rebalance-12.tar.zst", false},
		// #1966 r2, N-a: a balance from v0.9 to v0.41 run as
		// `balance s3://bk/a/b//uploads/U` recorded its keys under "a/b//".
		{"a/b/", "a/b//uploads/U/shard-1/chunk-rebalance-2.tar", true},
		{"p", "p//uploads/U1/files/mirror/uploads/x/shard-1/chunk-rebalance-2.tar", false},
		// N-b: exactly four segments.
		{"p", "uploads/A/shard-0/chunk-rebalance-1.tar/x", false},
	} {
		assert.Equal(t, tc.want, IsRebalanceChunkKey(tc.prefix, "bkt", tc.key), "prefix %q, key %q", tc.prefix, tc.key)
	}
}

// markedManifest is a version whose check of its balanced files is
// recorded, with one file a balance moved and recorded the origin of.
func markedManifest(id string) *Manifest {
	return &Manifest{
		Version: ManifestVersion, UploadID: id, Bucket: "bkt", Prefix: "p", CreatedAt: time.Unix(1_700_000_000, 0).UTC(),
		RebalanceCheck: &RebalanceCheck{CheckedAt: time.Unix(1_700_000_100, 0).UTC(), CargoshipVersion: "0.52.0",
			Unresolved: []string{"b.txt"}},
		Files: []FileEntry{{Path: id + ".txt", S3Key: "uploads/" + id + "/shard-1/chunk-rebalance-9.tar.zst",
			RebalancedFrom: "uploads/" + id + "/shard-0/chunk-0.tar.zst"}},
		Chunks: []ChunkEntry{{S3Key: "uploads/" + id + "/shard-1/chunk-rebalance-9.tar.zst", FilePaths: []string{id + ".txt"}}},
		Shards: []ShardEntry{},
	}
}

// TestMergeChain_KeepsTheRebalanceCheckOfOneVersionOnly pins that the mark
// vouches only for the manifest it is in: a merged chain, which a
// compaction stores, is another manifest, with entries of the older
// versions too, so it has none. Each entry keeps its RebalancedFrom.
func TestMergeChain_KeepsTheRebalanceCheckOfOneVersionOnly(t *testing.T) {
	v2, v1 := markedManifest("v2"), markedManifest("v1")
	assert.Same(t, v2, MergeChain([]*Manifest{v2}))
	assert.NotNil(t, MergeChain([]*Manifest{v2}).RebalanceCheck)

	eff := MergeChain([]*Manifest{v2, v1})
	assert.Nil(t, eff.RebalanceCheck, "a merged chain isn't the checked manifest")
	assert.NotNil(t, v2.RebalanceCheck, "the newest version keeps its own mark")
	from := map[string]string{}
	for _, f := range eff.Files {
		from[f.Path] = f.RebalancedFrom
	}
	assert.Equal(t, map[string]string{"v1.txt": "uploads/v1/shard-0/chunk-0.tar.zst",
		"v2.txt": "uploads/v2/shard-0/chunk-0.tar.zst"}, from)
}

// TestRelocateUploadID_ReRootsRebalancedFrom pins that a copy of an upload
// read under another ID names its moved files' origins as it names its
// chunks: at the copy's root when they were the original's, and as they
// were when another upload's.
func TestRelocateUploadID_ReRootsRebalancedFrom(t *testing.T) {
	m := &Manifest{UploadID: "A", Bucket: "bkt", Prefix: "p", Files: []FileEntry{
		{Path: "a", S3Key: "uploads/A/shard-1/chunk-rebalance-9.tar.zst", RebalancedFrom: "uploads/A/shard-0/chunk-0.tar.zst"},
		{Path: "b", S3Key: "uploads/A/shard-1/chunk-rebalance-9.tar.zst", RebalancedFrom: "uploads/A0/shard-0/chunk-0.tar.zst"},
		{Path: "c", S3Key: "uploads/A/shard-0/chunk-1.tar.zst"},
	}}
	RelocateUploadID(m, "B")
	assert.Equal(t, "p/uploads/B/shard-0/chunk-0.tar.zst", m.Files[0].RebalancedFrom)
	assert.Equal(t, "uploads/A0/shard-0/chunk-0.tar.zst", m.Files[1].RebalancedFrom, "another upload's chunk stays")
	assert.Empty(t, m.Files[2].RebalancedFrom)
	assert.True(t, IsRebalanceChunkKey(m.Prefix, m.Bucket, m.Files[0].S3Key), "a re-rooted rebalance chunk key is still one")
}

// TestRebalanceProvenance_IsAdditive pins #1940's compatibility: a manifest
// that records neither field is written byte for byte as before, at the same
// format version and with no new required feature, so every release reads
// it; one that records both validates against schema.json and reads back
// whole.
func TestRebalanceProvenance_IsAdditive(t *testing.T) {
	plain := &Manifest{Version: ManifestVersion, UploadID: "A", Bucket: "bkt", Prefix: "p",
		Files: []FileEntry{{Path: "a", S3Key: "uploads/A/shard-0/chunk-0.tar.zst"}}}
	data, err := json.Marshal(plain)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "rebalance")

	m := markedManifest("A")
	data, err = json.Marshal(m)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"rebalance_check":{"checked_at":"2023-11-14T22:15:00Z","cargoship_version":"0.52.0","unresolved":["b.txt"]}`)
	assert.Contains(t, string(data), `"rebalanced_from":"uploads/A/shard-0/chunk-0.tar.zst"`)
	assert.Equal(t, "2.3", m.Version, "no format version bump")
	assert.Empty(t, m.RequiredFeatures, "no required feature: a release that doesn't know the fields reads the manifest")
	problems, err := ValidateAgainstSchema(data)
	require.NoError(t, err)
	assert.Empty(t, problems)
	// schema.json types the mark: a check with no time, or a time that isn't
	// a string, isn't one.
	bad := strings.Replace(string(data), `"checked_at":"2023-11-14T22:15:00Z"`, `"checked_at":17`, 1)
	problems, err = ValidateAgainstSchema([]byte(bad))
	require.NoError(t, err)
	assert.NotEmpty(t, problems, "schema.json types rebalance_check")
	// A mark records when it was made and by which release (#1966 review,
	// N1): one without either isn't a check's.
	for _, field := range []string{"checked_at", "cargoship_version"} {
		var doc map[string]any
		require.NoError(t, json.Unmarshal(data, &doc))
		delete(doc["rebalance_check"].(map[string]any), field)
		without, err := json.Marshal(doc)
		require.NoError(t, err)
		problems, err = ValidateAgainstSchema(without)
		require.NoError(t, err)
		assert.Contains(t, problems, `(root).rebalance_check: missing required field "`+field+`"`)
	}
	var back Manifest
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, m.RebalanceCheck, back.RebalanceCheck)
	assert.Equal(t, m.Files[0].RebalancedFrom, back.Files[0].RebalancedFrom)

	// A release that doesn't know the fields (here, a decode into a struct
	// without them) drops them when it rewrites the manifest: the manifest is
	// left unmarked and its entries unrecorded, which fails closed.
	type oldFile struct {
		Path  string `json:"path"`
		S3Key string `json:"s3_key"`
	}
	type oldManifest struct {
		UploadID string    `json:"upload_id"`
		Files    []oldFile `json:"files"`
	}
	var old oldManifest
	require.NoError(t, json.Unmarshal(data, &old))
	rewritten, err := json.Marshal(old)
	require.NoError(t, err)
	assert.NotContains(t, string(rewritten), "rebalance_check")
	assert.NotContains(t, string(rewritten), "rebalanced_from")
}
