package staging

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAnalyzeChunk_StoresAtTheCapAsBelowIt pins I1 of #2530's review. Once
// MaxHashCacheSize chunks were stored, each store sorted all of them to
// evict one, under the deduplicator's lock: 6-20 ms a chunk at the default
// 10,000, which each staging worker waited on. A store at the cap costs
// what one below it does.
func TestAnalyzeChunk_StoresAtTheCapAsBelowIt(t *testing.T) {
	cd := NewChunkDeduplicator(nil)
	limit := cd.hashCacheLimit()
	parts := make([][]byte, limit+3)
	for i := range parts {
		parts[i] = randomPart2494(t, 2<<10)
	}
	for _, part := range parts[:limit-3] {
		cd.AnalyzeChunk(part, "binary")
	}
	below := allocated2494(t, func(i int) { cd.AnalyzeChunk(parts[limit-3+i], "binary") })
	cd.mu.RLock()
	require.Len(t, cd.chunkHashes, limit)
	cd.mu.RUnlock()
	at := allocated2494(t, func(i int) { cd.AnalyzeChunk(parts[limit+i], "binary") })
	cd.mu.RLock()
	require.Len(t, cd.chunkHashes, limit, "each store at the cap evicts one")
	cd.mu.RUnlock()
	assert.Less(t, at, below+4<<10, "a store at the cap allocated %d bytes, one below it %d", at, below)
}

// TestStagingBufferManager_ADeltaChildHoldsItsOwnBytes pins what #2530's
// review found its edit of #2449's test lost: with no delta chain, the
// test took no delta. A chunk the deduplicator delta-compresses against a
// stored one holds its own bytes, under its own hash.
func TestStagingBufferManager_ADeltaChildHoldsItsOwnBytes(t *testing.T) {
	sbm := startedTestManager(t)
	a := testParts2429(t, 1, 64<<10)[0]
	stage2025(t, sbm, "a", a)
	b := bytes.Clone(a)
	_, err := rand.Read(b[:len(b)/20])
	require.NoError(t, err)
	c := stage2025(t, sbm, "b", b)
	require.Equal(t, ActionDeltaCompress, c.DeduplicationAction, "b is a's first delta child")
	sumA := sha256.Sum256(a)
	require.Equal(t, hex.EncodeToString(sumA[:]), c.DeltaParent)

	got, err := sbm.GetStagedChunk("b")
	require.NoError(t, err)
	assert.True(t, bytes.Equal(b, got.Data), "b holds its own bytes")
	sumB := sha256.Sum256(b)
	assert.Equal(t, hex.EncodeToString(sumB[:]), got.Hash, "b is named by its own bytes")
}

// TestAnalyzeChunk_FindsACopyOfASimilarChunk pins #2530's review, Q4: a
// chunk found similar to one whose delta chain is full, or to any with
// delta compression off, which #2494 made find similar chunks, wasn't
// indexed, so a copy of it later wasn't found a duplicate, and held its
// bytes again. It is indexed, under its own hash, which holds its own bytes.
func TestAnalyzeChunk_FindsACopyOfASimilarChunk(t *testing.T) {
	config := DefaultDeduplicationConfig()
	config.EnableDeltaCompression = false
	cd := NewChunkDeduplicator(config)
	a := randomPart2494(t, 64<<10)
	b := bytes.Clone(a)
	_, err := rand.Read(b[:len(b)/20])
	require.NoError(t, err)
	require.Equal(t, ActionStore, cd.AnalyzeChunk(a, "binary").RecommendedAction)
	require.Equal(t, ActionSimilarityReplace, cd.AnalyzeChunk(b, "binary").RecommendedAction)

	again := cd.AnalyzeChunk(b, "binary")
	assert.True(t, again.IsDuplicate, "a copy of b")
	assert.Equal(t, ActionDuplicate, again.RecommendedAction)
	assert.Equal(t, cd.computeStrongHash(b), again.ExistingHash)
}

// TestStagingBufferManager_ACopyOfASimilarChunkSharesItsBytes is
// TestAnalyzeChunk_FindsACopyOfASimilarChunk through the staging buffer:
// the copy shares the bytes of the similar chunk, which are its own.
func TestStagingBufferManager_ACopyOfASimilarChunkSharesItsBytes(t *testing.T) {
	sbm := startedTestManager(t)
	sbm.deduplicator.config.MaxDeltaChainLength = 0 // each chain is full
	a := testParts2429(t, 1, 64<<10)[0]
	stage2025(t, sbm, "a", a)
	b := bytes.Clone(a)
	_, err := rand.Read(b[:len(b)/20])
	require.NoError(t, err)
	require.Equal(t, ActionStore, stage2025(t, sbm, "b", b).DeduplicationAction, "b, found similar, is stored as a plain chunk is")

	c := stage2025(t, sbm, "c", b)
	assert.True(t, c.IsDuplicate, "c is a copy of b")
	got, err := sbm.GetStagedChunk("c")
	require.NoError(t, err)
	assert.True(t, bytes.Equal(b, got.Data), "c has b's bytes")
}

// TestMaxHashCacheSize_ZeroIsTheDefault pins #2530's review, N3: a
// MaxHashCacheSize of 0 or less is a cap of 10,000, not none.
func TestMaxHashCacheSize_ZeroIsTheDefault(t *testing.T) {
	for _, limit := range []int{0, -1} {
		config := DefaultDeduplicationConfig()
		config.MaxHashCacheSize = limit
		assert.Equal(t, 10_000, NewChunkDeduplicator(config).hashCacheLimit(), "%d", limit)
	}
}

// TestCleanupOldEntries_RemovesEachExpired pins that the expiry, which now
// reads the lru from its least recent end, still removes each entry last
// stored or found too long ago, and stops at the first that wasn't.
func TestCleanupOldEntries_RemovesEachExpired(t *testing.T) {
	config := DefaultDeduplicationConfig()
	config.MaxHashCacheSize = 3
	config.HashCacheExpirationTime = time.Minute
	cd := NewChunkDeduplicator(config)
	old := [][]byte{randomPart2494(t, 2<<10), randomPart2494(t, 2<<10)}
	for _, part := range old {
		cd.AnalyzeChunk(part, "binary")
	}
	cd.mu.Lock()
	for _, info := range cd.chunkHashes {
		info.LastAccessedAt = info.LastAccessedAt.Add(-time.Hour)
	}
	cd.mu.Unlock()
	kept := [][]byte{randomPart2494(t, 2<<10), randomPart2494(t, 2<<10)}
	for _, part := range kept {
		cd.AnalyzeChunk(part, "binary") // the second takes it past the cap
	}

	cd.mu.RLock()
	defer cd.mu.RUnlock()
	assert.Len(t, cd.chunkHashes, 2, "the two expired go, though one would bring it to the cap")
	for _, part := range kept {
		assert.Contains(t, cd.chunkHashes, cd.computeStrongHash(part))
	}
	assert.Equal(t, 2, cd.lru.Len())
}
