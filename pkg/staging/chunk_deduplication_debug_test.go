package staging

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDebugSimilarityDetection(t *testing.T) {
	config := DefaultDeduplicationConfig()
	config.SimilarityThreshold = 0.5 // Lower threshold for testing
	config.ChunkSizeThreshold = 10   // Very low threshold for testing
	config.RollingWindowSize = 8     // Small window for better granularity
	deduplicator := NewChunkDeduplicator(config)

	// Create test data with high similarity (most windows should be identical)
	baseData := []byte("The quick brown fox jumps over the lazy dog and runs through the meadow")
	modifiedData := []byte("The quick brown fox jumps over the lazy cat and runs through the meadow")

	t.Logf("Base data length: %d", len(baseData))
	t.Logf("Modified data length: %d", len(modifiedData))

	// Store base chunk
	result1 := deduplicator.AnalyzeChunk(baseData, "text/plain")
	t.Logf("Result1: Action=%d", result1.RecommendedAction)

	// Check internal state
	deduplicator.mu.RLock()
	t.Logf("Stored chunks: %d", len(deduplicator.chunkHashes))
	t.Logf("Size index entries: %d", len(deduplicator.sizeIndex))
	t.Logf("Weak hash entries: %d", len(deduplicator.weakHashMap))
	deduplicator.mu.RUnlock()

	// Analyze modified chunk
	result2 := deduplicator.AnalyzeChunk(modifiedData, "text/plain")
	t.Logf("Result2: IsDuplicate=%v, SimilarityScore=%f, Action=%d",
		result2.IsDuplicate, result2.SimilarityScore, result2.RecommendedAction)

	// Test the shingles' sketches directly (#2494)
	sketch1 := newShingleSketch(baseData, config.RollingWindowSize)
	sketch2 := newShingleSketch(modifiedData, config.RollingWindowSize)

	t.Logf("Sketch1 count: %d", len(sketch1.hashes))
	t.Logf("Sketch2 count: %d", len(sketch2.hashes))
	assert.True(t, sketch1.complete && sketch2.complete, "under 256 shingles each, the sketches hold them all")

	common := 0
	for _, h := range sketch1.hashes {
		if slices.Contains(sketch2.hashes, h) {
			common++
		}
	}
	t.Logf("Common shingles: %d", common)

	similarity := sketch1.similarity(sketch2)
	t.Logf("Jaccard similarity: %f", similarity)
	assert.InDelta(t, float64(common)/float64(len(sketch1.hashes)+len(sketch2.hashes)-common), similarity, 1e-12)
	if common > 0 {
		assert.True(t, similarity > 0, "Expected some similarity when common shingles exist")
	}
}

func TestDebugWeakHashCollision(t *testing.T) {
	config := DefaultDeduplicationConfig()
	config.EnableWeakHashing = true
	deduplicator := NewChunkDeduplicator(config)

	baseData := []byte("test data for weak hash collision detection with sufficient length")
	similarData := []byte("test data for weak hash collision detection with sufficient size")

	// Check weak hashes
	weakHash1 := deduplicator.computeWeakHash(baseData)
	weakHash2 := deduplicator.computeWeakHash(similarData)

	t.Logf("Weak hash 1: %d", weakHash1)
	t.Logf("Weak hash 2: %d", weakHash2)

	// Store first chunk
	result1 := deduplicator.AnalyzeChunk(baseData, "text/plain")
	t.Logf("First chunk stored, action: %d", result1.RecommendedAction)

	// Check if weak hash was stored
	deduplicator.mu.RLock()
	candidates := deduplicator.weakHashMap[weakHash2]
	t.Logf("Candidates for weak hash %d: %d", weakHash2, len(candidates))
	deduplicator.mu.RUnlock()

	// Analyze second chunk
	result2 := deduplicator.AnalyzeChunk(similarData, "text/plain")
	t.Logf("Second chunk result: similarity=%f, action=%d", result2.SimilarityScore, result2.RecommendedAction)
}

func TestDebugSizeIndexing(t *testing.T) {
	config := DefaultDeduplicationConfig()
	config.EnableSimilarityDetection = true
	deduplicator := NewChunkDeduplicator(config)

	// Create data of similar sizes
	data1 := make([]byte, 1000)
	data2 := make([]byte, 1050) // Within 10% size variance

	for i := range data1 {
		data1[i] = byte(i % 256)
	}
	for i := range data2 {
		data2[i] = byte(i % 256)
	}

	// Store first chunk
	result1 := deduplicator.AnalyzeChunk(data1, "application/test")
	t.Logf("First chunk stored: %d bytes, action: %d", len(data1), result1.RecommendedAction)

	// Check size indexing
	deduplicator.mu.RLock()
	sizeEntries := 0
	for size, chunks := range deduplicator.sizeIndex {
		t.Logf("Size %d has %d chunks", size, len(chunks))
		sizeEntries += len(chunks)
	}
	deduplicator.mu.RUnlock()
	t.Logf("Total size index entries: %d", sizeEntries)

	// Analyze second chunk
	result2 := deduplicator.AnalyzeChunk(data2, "application/test")
	t.Logf("Second chunk result: similarity=%f, bytes_saved=%d", result2.SimilarityScore, result2.BytesSaved)
}
