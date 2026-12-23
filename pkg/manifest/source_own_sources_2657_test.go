package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewReadChain_SamplesOnlyChunkAndFileKeys pins what dataset prune's
// key-continuity check relies on (the #2657 review, round 4, finding 3): the
// guard HEADs, of a version's data, only the keys its chunks and files record
// (namedObjectKeys), never its Shards[].ChunkKeys, nor a file's OriginalS3Key
// or RebalancedFrom. Prune judges a removed version by a copy that names only
// the chunks and files of it that it deletes (deletedPart): a source sampled
// here that the copy didn't filter would have data a kept version names, which
// prune keeps, judged as deleted.
func TestNewReadChain_SamplesOnlyChunkAndFileKeys(t *testing.T) {
	const prefix = "p"
	const chunk = "uploads/v1/shard-0/chunk-0.tar.zst"
	m := &Manifest{UploadID: "v1", Prefix: prefix,
		Shards: []ShardEntry{{ID: 0, Prefix: "uploads/v1/shard-0", ChunkCount: 1, ChunkKeys: []string{chunk}}},
		Files: []FileEntry{{Path: "a.txt", OriginalS3Key: "uploads/v1/files/a.txt",
			RebalancedFrom: "uploads/v1/shard-1/chunk-1.tar.zst"}}}
	rc := NewReadChain(prefix, []*Manifest{m}, nil)
	require.Len(t, rc.versions, 1)
	assert.Empty(t, rc.versions[0].own, "no chunk or file records a key: nothing is sampled")
	assert.Empty(t, rc.versions[0].foreign)

	m.Chunks = []ChunkEntry{{ID: 0, S3Key: chunk}}
	m.Files[0].S3Key = "uploads/v1/files/b.txt"
	rc = NewReadChain(prefix, []*Manifest{m}, nil)
	at := NewObjectKeys(m, prefix)
	assert.Equal(t, []string{at.Key(chunk), at.Key(m.Files[0].S3Key)}, rc.versions[0].own,
		"its chunks' keys, then its files'")
}
