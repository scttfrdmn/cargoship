package staging

import (
	"cmp"
	"crypto/rand"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// store2540 stores data in cd as AnalyzeChunk does, of content type binary,
// and is its hash. Two calls with the same bytes are two workers that each
// found them not yet stored, and stored them, at once.
func store2540(t *testing.T, cd *ChunkDeduplicator, data []byte) string {
	t.Helper()
	strong, weak := cd.computeChunkHashes(data)
	cd.storeChunkHash(data, newShingleSketch(data, cd.config.RollingWindowSize), strong, weak, "binary", "")
	return strong
}

// stored2540 is the chunk cd keeps under hash, or nil.
func stored2540(cd *ChunkDeduplicator, hash string) *ChunkHashInfo {
	cd.mu.RLock()
	defer cd.mu.RUnlock()
	return cd.chunkHashes[hash]
}

// agree2540 checks that the chunks cd keeps, its lru, and each of its
// indexes hold the same chunks, each once: the cap counts the chunks kept,
// and evicts from the lru, so a chunk in an index or the lru that isn't
// kept is never evicted, and one kept that isn't in the lru never is.
func agree2540(t *testing.T, cd *ChunkDeduplicator) {
	t.Helper()
	cd.mu.RLock()
	defer cd.mu.RUnlock()
	var kept []*ChunkHashInfo
	for hash, c := range cd.chunkHashes {
		require.Equal(t, hash, c.StrongHash)
		kept = append(kept, c)
	}
	bySeq := func(a, b *ChunkHashInfo) int { return cmp.Compare(a.seq, b.seq) }
	slices.SortFunc(kept, bySeq)
	held := func(name string, chunks []*ChunkHashInfo) {
		t.Helper()
		slices.SortFunc(chunks, bySeq)
		require.Equal(t, len(kept), len(chunks), "%s holds a chunk for each kept, and no other", name)
		for i := range kept {
			require.Same(t, kept[i], chunks[i], "%s holds the chunks kept", name)
		}
	}
	var lru []*ChunkHashInfo
	for e := cd.lru.Front(); e != nil; e = e.Next() {
		lru = append(lru, e.Value.(*ChunkHashInfo))
	}
	held("the lru", lru)
	held("the size index", flat2540(cd.sizeIndex))
	if cd.config.EnableWeakHashing {
		held("the weak hash index", flat2540(cd.weakHashMap))
	}
	if cd.config.EnableContentAwareness {
		held("the content index", flat2540(cd.contentIndex))
	}
}

// flat2540 is each chunk an index holds, under any key.
func flat2540[K comparable](index map[K][]*ChunkHashInfo) []*ChunkHashInfo {
	var all []*ChunkHashInfo
	for _, chunks := range index {
		all = append(all, chunks...)
	}
	return all
}

func TestStoreChunkHash_KeepsAChunkStoredTwiceOnce(t *testing.T) {
	config := DefaultDeduplicationConfig()
	config.MaxHashCacheSize = 2
	cd := NewChunkDeduplicator(config)
	x := randomPart2494(t, 4<<10)
	hx := store2540(t, cd, x)
	store2540(t, cd, x)
	agree2540(t, cd)

	store2540(t, cd, randomPart2494(t, 4<<10))
	agree2540(t, cd)
	require.Equal(t, ActionDuplicate, cd.AnalyzeChunk(x, "binary").RecommendedAction)
	store2540(t, cd, randomPart2494(t, 4<<10))
	agree2540(t, cd)
	assert.NotNil(t, stored2540(cd, hx), "x, found last, is kept")
	assert.Equal(t, ActionDuplicate, cd.AnalyzeChunk(x, "binary").RecommendedAction)
}

// TestStoreChunkHash_EvictsAChunkStoredTwiceWhole is the second test of the
// #2530 review's comment on #2540: with the chunk first stored found after
// the second store, and both evicted, the lru and each index hold the
// chunks kept, and none of x's. It kills an index removal by hash.
func TestStoreChunkHash_EvictsAChunkStoredTwiceWhole(t *testing.T) {
	config := DefaultDeduplicationConfig()
	config.MaxHashCacheSize = 2
	cd := NewChunkDeduplicator(config)
	x := randomPart2494(t, 4<<10)
	hx := store2540(t, cd, x)
	first := stored2540(cd, hx)
	store2540(t, cd, x)
	cd.touch(first)
	store2540(t, cd, randomPart2494(t, 4<<10))
	agree2540(t, cd)
	for range 2 {
		store2540(t, cd, randomPart2494(t, 4<<10))
	}
	agree2540(t, cd)
	assert.Nil(t, stored2540(cd, hx), "x is evicted")
	cd.mu.RLock()
	defer cd.mu.RUnlock()
	for _, chunks := range cd.sizeIndex {
		for _, c := range chunks {
			assert.NotEqual(t, hx, c.StrongHash, "the size index holds none of x's")
		}
	}
}

// TestStoreChunkHash_CountsAChunkStoredTwiceOnceToTheCap is the third test
// the #2530 review asked for on #2540: only the chunks kept count toward the
// cap. With room for three, x stored twice, the first of them found, and
// two more stored, each of the three is kept.
func TestStoreChunkHash_CountsAChunkStoredTwiceOnceToTheCap(t *testing.T) {
	config := DefaultDeduplicationConfig()
	config.MaxHashCacheSize = 3
	cd := NewChunkDeduplicator(config)
	x := randomPart2494(t, 4<<10)
	hx := store2540(t, cd, x)
	first := stored2540(cd, hx)
	store2540(t, cd, x)
	cd.touch(first)
	ha := store2540(t, cd, randomPart2494(t, 4<<10))
	hb := store2540(t, cd, randomPart2494(t, 4<<10))
	agree2540(t, cd)
	for name, hash := range map[string]string{"x": hx, "a": ha, "b": hb} {
		assert.NotNil(t, stored2540(cd, hash), "%s is kept", name)
	}
}

// TestDetermineDeduplicationAction_FindsItselfADuplicate pins #2540: bytes
// stored by a concurrent store after they were found not yet stored are the
// chunk most like them, and were made a delta of themselves, a child of
// their own chunk. They are its duplicate.
func TestDetermineDeduplicationAction_FindsItselfADuplicate(t *testing.T) {
	cd := NewChunkDeduplicator(nil)
	x := randomPart2494(t, 16<<10)
	require.Nil(t, cd.checkExactDuplicate(cd.computeStrongHash(x), x), "x isn't stored yet")
	hx := store2540(t, cd, x) // the concurrent store
	kept := stored2540(cd, hx)

	strong, weak := cd.computeChunkHashes(x)
	sketch := newShingleSketch(x, cd.config.RollingWindowSize)
	best, similarity := cd.analyzeSimilarity(int64(len(x)), sketch, cd.findSimilarityCandidates(weak, x), "binary")
	require.Same(t, kept, best, "x is the chunk most like x")
	result := cd.determineDeduplicationAction(x, sketch, strong, weak, "binary", best, similarity)
	assert.Equal(t, ActionDuplicate, result.RecommendedAction)
	assert.True(t, result.IsDuplicate)
	assert.Equal(t, hx, result.ExistingHash)
	assert.Empty(t, result.DeltaParent, "x is no delta of itself")
	cd.mu.RLock()
	assert.Empty(t, kept.DeltaChildren, "x is no delta child of itself")
	cd.mu.RUnlock()
	agree2540(t, cd)
}

// TestAnalyzeChunk_StoresBytesAnalyzedAtOnceOnce is the test #2540 asked
// for: workers analyzing the same bytes at once, as two streams of the same
// file do, keep one chunk for them, which the lru and each index hold, and
// each finds them a new chunk to store, or a duplicate: not a delta of, or
// similar to, themselves.
func TestAnalyzeChunk_StoresBytesAnalyzedAtOnceOnce(t *testing.T) {
	cd := NewChunkDeduplicator(nil)
	const workers, rounds = 8, 16
	for range rounds {
		part := randomPart2494(t, 32<<10)
		results := make([]*DeduplicationResult, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := range workers {
			wg.Go(func() {
				<-start
				results[w] = cd.AnalyzeChunk(part, "binary")
			})
		}
		close(start)
		wg.Wait()
		for _, r := range results {
			assert.Contains(t, []DeduplicationAction{ActionStore, ActionDuplicate}, r.RecommendedAction,
				"a copy of the bytes is a duplicate, not a delta of or similar to itself")
			assert.Empty(t, r.DeltaParent)
		}
		agree2540(t, cd)
	}
	cd.mu.RLock()
	defer cd.mu.RUnlock()
	assert.Len(t, cd.chunkHashes, rounds, "one chunk for each part")
}

// TestAnalyzeChunk_MakesBytesAnalyzedAtOnceOneDeltaChild pins #2540: of
// workers analyzing the same bytes, like a stored chunk, at once, each that
// made them a delta of it added them to its delta children, so the copies
// took more than one of its chain's places. They are its child once.
func TestAnalyzeChunk_MakesBytesAnalyzedAtOnceOneDeltaChild(t *testing.T) {
	const workers, rounds = 8, 8
	for range rounds {
		cd := NewChunkDeduplicator(nil)
		base := randomPart2494(t, 32<<10)
		hb := store2540(t, cd, base)
		part := slices.Clone(base)
		_, err := rand.Read(part[:len(part)/50])
		require.NoError(t, err)
		results := make([]*DeduplicationResult, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := range workers {
			wg.Go(func() {
				<-start
				results[w] = cd.AnalyzeChunk(part, "binary")
			})
		}
		close(start)
		wg.Wait()
		for _, r := range results {
			if r.RecommendedAction != ActionDuplicate {
				assert.Equal(t, ActionDeltaCompress, r.RecommendedAction, "a copy is a duplicate or base's delta")
				assert.Equal(t, hb, r.DeltaParent)
			}
		}
		cd.mu.RLock()
		assert.Equal(t, []string{cd.computeStrongHash(part)}, stored2540NoLock(cd, hb).DeltaChildren, "the part is base's child once")
		cd.mu.RUnlock()
		agree2540(t, cd)
	}
}

// stored2540NoLock is stored2540 with cd.mu held.
func stored2540NoLock(cd *ChunkDeduplicator, hash string) *ChunkHashInfo {
	return cd.chunkHashes[hash]
}

// TestAnalyzeChunk_DeltasAtOnceKeepTheirChainsCap is the -race test #2540
// asked for: workers analyzing similar chunks at once, with delta
// compression on. A chunk's delta children were counted, for the chain's
// cap, without the deduplicator's lock, while a concurrent store added to
// them, and by more than one worker before either added one, so more than
// MaxDeltaChainLength could be added. Under -race, the race fails it.
func TestAnalyzeChunk_DeltasAtOnceKeepTheirChainsCap(t *testing.T) {
	const workers, each, chain = 8, 8, 4
	config := DefaultDeduplicationConfig()
	config.MaxDeltaChainLength = chain
	for range 4 {
		cd := NewChunkDeduplicator(config)
		base := randomPart2494(t, 16<<10)
		require.Equal(t, ActionStore, cd.AnalyzeChunk(base, "binary").RecommendedAction)
		// Each part is base with its own 1% of it changed.
		parts := make([][]byte, workers*each)
		step := len(base) / 100
		for i := range parts {
			parts[i] = slices.Clone(base)
			_, err := rand.Read(parts[i][i*step : (i+1)*step])
			require.NoError(t, err)
		}
		results := make([]*DeduplicationResult, len(parts))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := range workers {
			wg.Go(func() {
				<-start
				for i := w * each; i < (w+1)*each; i++ {
					results[i] = cd.AnalyzeChunk(parts[i], "binary")
				}
			})
		}
		close(start)
		wg.Wait()

		deltas := map[string]int{}
		for _, r := range results {
			if r.RecommendedAction == ActionDeltaCompress {
				deltas[r.DeltaParent]++
			}
		}
		require.NotEmpty(t, deltas, "the parts were delta compressed")
		for parent, n := range deltas {
			assert.LessOrEqual(t, n, chain, "a chunk is the delta parent of at most %d", chain)
			if c := stored2540(cd, parent); c != nil {
				cd.mu.RLock()
				assert.Len(t, c.DeltaChildren, n, "its delta children are those made")
				cd.mu.RUnlock()
			}
		}
		agree2540(t, cd)
	}
}
