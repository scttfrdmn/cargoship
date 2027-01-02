package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The third review of #1637: an object's key follows from the entry that
// records it and the writer that recorded it, rather than from probing every
// key an earlier release might have named.

// TestRestoreVerify_PriorKeyOnlyForBalanceChunks: only balance --execute from
// v0.42.0 until #1637 wrote a chunk where the resolution before #1637 named
// it, and only a chunk it made, which it names "chunk-rebalance-<n>". Another
// chunk's prior key holds some other object, such as the same upload's copy
// at the bucket root, and a read of a chunk gone from its key must not find
// that.
func TestRestoreVerify_PriorKeyOnlyForBalanceChunks(t *testing.T) {
	for _, l := range layouts1637 {
		t.Run(l.name, func(t *testing.T) {
			m, store, at := chunkedArchive1637(t, l.bucket, l.prefix)
			prior := resolveBefore1637(l.prefix, l.bucket, chunk1637)
			if prior == at {
				t.Skip("the two resolutions agree here")
			}
			store.objects = map[string][]byte{prior: store.objects[at]}

			chunks, err := NewDeepVerifier(m, store).VerifyChunks(context.Background())
			require.NoError(t, err)
			assert.False(t, chunks.Passed(), "a chunk gone from its key is missing, not read at %s", prior)
			stats, err := NewSelectiveExtractor(m, store, 0).BatchRestore(restoreCtx(t), []string{"data/a.txt"}, t.TempDir())
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Failed)
			assert.NotContains(t, store.askedFor(), prior)
		})
	}
}

// TestRestoreVerify_ScopedKeyHasNoPrior: a chunk key recorded already scoped
// under the prefix, as RelocateUploadID records one, resolved to itself before
// #1637 too. Its prior key was taken from the resolved key as if that were
// recorded relative, which named "uploads/<id>/…" under the prefix "uploads":
// a key no release named, where the bucket root's copy keeps its chunk.
func TestRestoreVerify_ScopedKeyHasNoPrior(t *testing.T) {
	const rebalanced = "uploads/20261205-0123456789abcdef/shard-1/chunk-rebalance-3.tar.zst"
	m, store, at := chunkedArchive1637(t, "b", "uploads")
	object := store.objects[at]
	scoped := "uploads/" + rebalanced
	m.Chunks[0].S3Key = scoped
	for i := range m.Files {
		m.Files[i].S3Key = scoped
	}
	require.Equal(t, scoped, resolveBefore1637(m.Prefix, m.Bucket, scoped), "the resolution before #1637 named the key itself")
	store.objects = map[string][]byte{rebalanced: object}

	chunks, err := NewDeepVerifier(m, store).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.False(t, chunks.Passed(), "a chunk gone from its key is missing, not read at %s", rebalanced)
	assert.NotContains(t, store.askedFor(), rebalanced)
}
