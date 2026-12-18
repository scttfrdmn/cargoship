package staging

import (
	"bytes"
	"crypto/rand"
	"math"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// allocated2494 is the least of the bytes each of three calls of f allocates,
// f given its call's index: the least, as other goroutines may allocate too.
func allocated2494(t *testing.T, f func(i int)) uint64 {
	t.Helper()
	least := uint64(math.MaxUint64)
	for i := range 3 {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f(i)
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	return least
}

// randomPart2494 is n bytes of crypto/rand.
func randomPart2494(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return b
}

// TestAnalyzeChunk_ComparesSameSizePartsInBoundedMemory pins #2494's first
// item. Each part of a multipart upload is the same size, so each was
// compared with each part stored before it, and each comparison built a map
// of both parts' shingles, an entry for each byte: 717 MiB and 21 s for the
// second of two 6 MiB parts. A part is compared by a sketch of its shingles
// of at most 256 hashes, made once.
func TestAnalyzeChunk_ComparesSameSizePartsInBoundedMemory(t *testing.T) {
	const size = 1 << 20
	cd := NewChunkDeduplicator(nil)
	cd.AnalyzeChunk(randomPart2494(t, size), "binary")
	parts := [][]byte{randomPart2494(t, size), randomPart2494(t, size), randomPart2494(t, size)}

	got := allocated2494(t, func(i int) { cd.AnalyzeChunk(parts[i], "binary") })
	assert.Less(t, got, uint64(size/4), "a 1 MiB part compared with up to three: %d bytes allocated", got)
}

// TestAnalyzeChunk_KeepsNoCopyOfAStoredPart pins #2494's second item: a
// stored chunk's hash kept a copy of its bytes, for delta compression, as
// long as the hash was kept, uncounted by the staging cap and kept after the
// chunk's release.
func TestAnalyzeChunk_KeepsNoCopyOfAStoredPart(t *testing.T) {
	cd := NewChunkDeduplicator(nil)
	require.True(t, cd.config.EnableDeltaCompression, "delta compression on, as it is by default")
	part := randomPart2494(t, 64<<10)
	require.Equal(t, ActionStore, cd.AnalyzeChunk(part, "binary").RecommendedAction)

	cd.mu.RLock()
	defer cd.mu.RUnlock()
	require.Len(t, cd.chunkHashes, 1)
	for _, info := range cd.chunkHashes {
		assert.Nil(t, info.ChunkData, "a copy of the part's %d bytes", len(part))
	}
}

// TestAnalyzeChunk_ComparesAtMost64StoredChunks pins #2494's candidate cap: a
// chunk was compared with every stored chunk of about its size, so the n-th
// part of an upload with each of the n-1 before it.
func TestAnalyzeChunk_ComparesAtMost64StoredChunks(t *testing.T) {
	cd := NewChunkDeduplicator(nil)
	for range 100 {
		cd.AnalyzeChunk(randomPart2494(t, 2<<10), "binary")
	}
	before := cd.GetStats().SimilarityComputations
	cd.AnalyzeChunk(randomPart2494(t, 2<<10), "binary")
	assert.LessOrEqual(t, cd.GetStats().SimilarityComputations-before, int64(64))
}

// TestMaxHashCacheSize_IsACap pins #2494's last dedupe item:
// MaxHashCacheSize wasn't a cap. Past it, only hashes over 24 hours old
// went. Those least recently stored or found go now, from each index too.
func TestMaxHashCacheSize_IsACap(t *testing.T) {
	newCD := func(limit int) *ChunkDeduplicator {
		config := DefaultDeduplicationConfig()
		config.MaxHashCacheSize = limit
		return NewChunkDeduplicator(config)
	}
	indexed := func(cd *ChunkDeduplicator) (bySize, byWeak, byType int) {
		for _, infos := range cd.sizeIndex {
			bySize += len(infos)
		}
		for _, infos := range cd.weakHashMap {
			byWeak += len(infos)
		}
		for _, infos := range cd.contentIndex {
			byType += len(infos)
		}
		return bySize, byWeak, byType
	}

	t.Run("a cap of 8", func(t *testing.T) {
		cd := newCD(8)
		for range 20 {
			cd.AnalyzeChunk(randomPart2494(t, 2<<10), "binary")
		}
		cd.mu.RLock()
		defer cd.mu.RUnlock()
		assert.Len(t, cd.chunkHashes, 8)
		assert.Len(t, cd.recentAccess, 8)
		bySize, byWeak, byType := indexed(cd)
		assert.Equal(t, []int{8, 8, 8}, []int{bySize, byWeak, byType}, "each index holds what's kept")
	})

	t.Run("the least recently found go first", func(t *testing.T) {
		cd := newCD(4)
		parts := make([][]byte, 5)
		for i := range parts {
			parts[i] = randomPart2494(t, 2<<10)
		}
		for _, part := range parts[:4] {
			cd.AnalyzeChunk(part, "binary")
		}
		require.True(t, cd.AnalyzeChunk(parts[0], "binary").IsDuplicate, "the first part, found again")
		cd.AnalyzeChunk(parts[4], "binary")

		cd.mu.RLock()
		defer cd.mu.RUnlock()
		assert.Len(t, cd.chunkHashes, 4)
		assert.Contains(t, cd.chunkHashes, cd.computeStrongHash(parts[0]), "found again, so kept")
		assert.NotContains(t, cd.chunkHashes, cd.computeStrongHash(parts[1]), "the least recent")
	})

	t.Run("0 takes the default", func(t *testing.T) {
		cd := newCD(0)
		for range 20 {
			cd.AnalyzeChunk(randomPart2494(t, 2<<10), "binary")
		}
		cd.mu.RLock()
		defer cd.mu.RUnlock()
		assert.Len(t, cd.chunkHashes, 20)
	})
}

// TestDetectRepetitivePatterns_FindsEachRunOnce pins #2494's third item.
// Bytes that repeat with a period repeat with each multiple of it, and a
// run of one byte with every period, so the search found the same run once
// for each: 241 times for a run of one byte, and a patterned part's profile
// held 617,021, which took 300 MB to build for a 16 MiB part. Each run is
// found once, by its shortest period, and a window holds at most 64.
func TestDetectRepetitivePatterns_FindsEachRunOnce(t *testing.T) {
	cpd := NewContentPatternDetector()

	t.Run("a run of one byte", func(t *testing.T) {
		got := cpd.detectRepetitivePatterns(bytes.Repeat([]byte{7}, 4096), 0)
		require.Len(t, got, 1)
		assert.Equal(t, ContentPattern{Type: PatternRepetitive, Length: 4096, Frequency: 256, Compressibility: 0.95}, got[0])
	})

	t.Run("a period of 100", func(t *testing.T) {
		data := randomBytes(4096, 21)
		copy(data[1000:], bytes.Repeat(randomBytes(100, 22), 9))
		got := cpd.detectRepetitivePatterns(data, 0)
		require.Len(t, got, 1, "not 200 too: %+v", got)
		assert.Equal(t, ContentPattern{Type: PatternRepetitive, Offset: 1000, Length: 900, Frequency: 9, Compressibility: 0.95}, got[0])
	})

	t.Run("64 at most", func(t *testing.T) {
		data := randomBytes(16<<10, 23)
		for i := range 100 {
			copy(data[i*160:], bytes.Repeat(randomBytes(16, byte(i)), 4))
		}
		assert.Len(t, cpd.detectRepetitivePatterns(data, 0), 64)
	})
}

// TestAnalyzeContent_AllocatesBoundedForPatternedData pins #2494's third
// item through AnalyzeContent: the analysis of a patterned part allocated
// 300 MB for the 10 MiB it reads of a 16 MiB part.
func TestAnalyzeContent_AllocatesBoundedForPatternedData(t *testing.T) {
	patterned := make([]byte, 10<<20)
	for i := range patterned {
		patterned[i] = byte(1 + (i>>12)%251)
	}
	got := allocated2494(t, func(int) {
		_, err := NewContentAnalyzer(DefaultStagingConfig()).AnalyzeContent(bytes.NewReader(patterned), "binary")
		require.NoError(t, err)
	})
	assert.Less(t, got, uint64(16<<20), "the analysis of 10 MiB of patterned data: %d bytes allocated", got)
}
