package staging

import (
	"cmp"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"slices"
	"sync"
	"time"
)

// ChunkDeduplicator provides intelligent data deduplication at chunk level.
type ChunkDeduplicator struct {
	chunkHashes    map[string]*ChunkHashInfo   // Hash -> chunk info
	sizeIndex      map[int64][]*ChunkHashInfo  // Size -> list of chunks
	contentIndex   map[string][]*ChunkHashInfo // Content type -> list of chunks
	recentAccess   map[string]time.Time        // Hash -> last access time
	duplicateStats *DeduplicationStats
	config         *DeduplicationConfig
	rollingHasher  *RollingHasher
	weakHashMap    map[uint64][]*ChunkHashInfo // Weak hash -> strong hash candidates
	stored         uint64                      // how many chunks have been stored, for ChunkHashInfo.seq
	lru            *list.List                  // of each *ChunkHashInfo stored, the most recently stored or found first
	mu             sync.RWMutex
}

// DeduplicationConfig configures chunk deduplication behavior.
type DeduplicationConfig struct {
	// Hash algorithm settings
	EnableWeakHashing      bool  `yaml:"enable_weak_hashing" json:"enable_weak_hashing"`
	EnableContentAwareness bool  `yaml:"enable_content_awareness" json:"enable_content_awareness"`
	ChunkSizeThreshold     int64 `yaml:"chunk_size_threshold" json:"chunk_size_threshold"`

	// Performance settings. MaxHashCacheSize is the most chunks whose hashes
	// are kept: past it, those least recently stored or found go (#2494).
	// 0 or less takes the default, 10,000.
	MaxHashCacheSize        int           `yaml:"max_hash_cache_size" json:"max_hash_cache_size"`
	HashCacheExpirationTime time.Duration `yaml:"hash_cache_expiration_time" json:"hash_cache_expiration_time"`
	EnableAsyncHashing      bool          `yaml:"enable_async_hashing" json:"enable_async_hashing"`

	// Similarity detection
	EnableSimilarityDetection bool    `yaml:"enable_similarity_detection" json:"enable_similarity_detection"`
	SimilarityThreshold       float64 `yaml:"similarity_threshold" json:"similarity_threshold"`
	RollingWindowSize         int     `yaml:"rolling_window_size" json:"rolling_window_size"`

	// Storage optimization
	EnableDeltaCompression bool `yaml:"enable_delta_compression" json:"enable_delta_compression"`
	MaxDeltaChainLength    int  `yaml:"max_delta_chain_length" json:"max_delta_chain_length"`
}

// DefaultDeduplicationConfig returns sensible defaults for chunk deduplication.
func DefaultDeduplicationConfig() *DeduplicationConfig {
	return &DeduplicationConfig{
		EnableWeakHashing:         true,
		EnableContentAwareness:    true,
		ChunkSizeThreshold:        1024,           // 1KB minimum for dedup
		MaxHashCacheSize:          10000,          // 10K hash entries
		HashCacheExpirationTime:   time.Hour * 24, // 24h cache expiration
		EnableAsyncHashing:        true,
		EnableSimilarityDetection: true,
		SimilarityThreshold:       0.8, // 80% similarity
		RollingWindowSize:         16,  // 16 byte rolling window
		EnableDeltaCompression:    true,
		MaxDeltaChainLength:       5, // Max 5 delta levels
	}
}

// ChunkHashInfo stores hash and metadata for a chunk.
type ChunkHashInfo struct {
	StrongHash     string
	WeakHash       uint64
	Size           int64
	ContentType    string
	CreatedAt      time.Time
	LastAccessedAt time.Time
	AccessCount    int64
	// ChunkData is not set.
	//
	// Deprecated: since #2494 a stored chunk keeps a sketch of its shingles
	// for the similarity check, not a copy of its bytes, which was kept for
	// as long as its hash, whatever the staging cap.
	ChunkData        []byte
	SimilarityVector []float64 // Feature vector for similarity detection
	DeltaParent      string    // Hash of parent chunk if this is a delta
	DeltaChildren    []string  // Hashes of child delta chunks
	CompressionRatio float64
	Entropy          float64

	sketch shingleSketch // the chunk's shingles, for the similarity check
	seq    uint64        // the order the chunks were stored in
	lru    *list.Element // its place in the deduplicator's lru, while it is in it
}

// DeduplicationStats tracks deduplication performance metrics.
type DeduplicationStats struct {
	TotalChunksProcessed   int64
	DuplicateChunksFound   int64
	SimilarChunksFound     int64
	BytesSaved             int64
	DeduplicationRatio     float64
	AverageHashTime        time.Duration
	CacheHitRate           float64
	WeakHashCollisions     int64
	StrongHashCollisions   int64
	SimilarityComputations int64
	DeltaCompressions      int64
	mu                     sync.RWMutex
}

// DeduplicationResult represents the result of chunk deduplication analysis.
type DeduplicationResult struct {
	IsDuplicate         bool
	IsSemanticDuplicate bool
	ExistingHash        string
	SimilarityScore     float64
	DeltaParent         string
	DeltaSize           int64
	BytesSaved          int64
	RecommendedAction   DeduplicationAction
}

// DeduplicationAction specifies what action to take for a chunk.
type DeduplicationAction int

const (
	ActionStore DeduplicationAction = iota
	ActionDuplicate
	ActionDeltaCompress
	ActionSimilarityReplace
)

// RollingHasher implements a rolling hash for similarity detection.
type RollingHasher struct {
	windowSize int
	polynomial uint64
}

// NewChunkDeduplicator creates a new chunk deduplicator.
func NewChunkDeduplicator(config *DeduplicationConfig) *ChunkDeduplicator {
	if config == nil {
		config = DefaultDeduplicationConfig()
	}

	return &ChunkDeduplicator{
		chunkHashes:    make(map[string]*ChunkHashInfo),
		sizeIndex:      make(map[int64][]*ChunkHashInfo),
		contentIndex:   make(map[string][]*ChunkHashInfo),
		recentAccess:   make(map[string]time.Time),
		duplicateStats: &DeduplicationStats{},
		config:         config,
		rollingHasher:  NewRollingHasher(config.RollingWindowSize),
		weakHashMap:    make(map[uint64][]*ChunkHashInfo),
		lru:            list.New(),
	}
}

// NewRollingHasher creates a new rolling hasher.
func NewRollingHasher(windowSize int) *RollingHasher {
	return &RollingHasher{
		windowSize: windowSize,
		polynomial: 0x1021, // CRC-16 polynomial
	}
}

// AnalyzeChunk performs comprehensive deduplication analysis on a chunk.
func (cd *ChunkDeduplicator) AnalyzeChunk(data []byte, contentType string) *DeduplicationResult {
	start := time.Now()
	defer cd.recordProcessingStats(start)

	// Skip deduplication for very small chunks
	if cd.isChunkTooSmall(data) {
		return &DeduplicationResult{
			RecommendedAction: ActionStore,
		}
	}

	// Compute hashes
	strongHash, weakHash := cd.computeChunkHashes(data)

	// Check for exact duplicate first
	if result := cd.checkExactDuplicate(strongHash, data); result != nil {
		return result
	}

	// The chunk's shingles, once, for the check and to store (#2494).
	var sketch shingleSketch
	if cd.config.EnableSimilarityDetection {
		sketch = newShingleSketch(data, cd.config.RollingWindowSize)
	}

	// Find similar chunk candidates
	candidates := cd.findSimilarityCandidates(weakHash, data)

	// Analyze similarity with candidates
	bestCandidate, bestSimilarity := cd.analyzeSimilarity(int64(len(data)), sketch, candidates, contentType)

	// Determine and execute action
	result := cd.determineDeduplicationAction(data, sketch, strongHash, weakHash, contentType, bestCandidate, bestSimilarity)

	return result
}

// recordProcessingStats records chunk processing statistics
func (cd *ChunkDeduplicator) recordProcessingStats(startTime time.Time) {
	cd.duplicateStats.mu.Lock()
	cd.duplicateStats.TotalChunksProcessed++
	cd.duplicateStats.AverageHashTime = time.Since(startTime)
	cd.duplicateStats.mu.Unlock()
}

// isChunkTooSmall checks if chunk is below the deduplication threshold
func (cd *ChunkDeduplicator) isChunkTooSmall(data []byte) bool {
	return int64(len(data)) < cd.config.ChunkSizeThreshold
}

// computeChunkHashes computes both strong and weak hashes for a chunk
func (cd *ChunkDeduplicator) computeChunkHashes(data []byte) (string, uint64) {
	strongHash := cd.computeStrongHash(data)
	var weakHash uint64
	if cd.config.EnableWeakHashing {
		weakHash = cd.computeWeakHash(data)
	}
	return strongHash, weakHash
}

// checkExactDuplicate checks if chunk is an exact duplicate
func (cd *ChunkDeduplicator) checkExactDuplicate(strongHash string, data []byte) *DeduplicationResult {
	cd.mu.RLock()
	existing, found := cd.chunkHashes[strongHash]
	cd.mu.RUnlock()

	if found {
		return cd.duplicateOf(existing, data)
	}
	return nil
}

// duplicateOf is the result for data, a copy of the bytes of existing, a
// stored chunk.
func (cd *ChunkDeduplicator) duplicateOf(existing *ChunkHashInfo, data []byte) *DeduplicationResult {
	cd.recordDuplicate(existing)
	cd.touch(existing)
	return &DeduplicationResult{
		IsDuplicate:       true,
		ExistingHash:      existing.StrongHash,
		BytesSaved:        int64(len(data)),
		RecommendedAction: ActionDuplicate,
	}
}

// maxSimilarityCandidates is how many stored chunks a chunk is compared
// with, at most: those stored last (#2494). Each part of a multipart upload
// is the same size, so it was compared with every part stored before it.
const maxSimilarityCandidates = 64

// findSimilarityCandidates finds potential similar chunks: those of its weak
// hash or of about its size, each once, the maxSimilarityCandidates stored
// last, in the order they were stored, so that of two as similar the first
// stored is taken, as it was.
func (cd *ChunkDeduplicator) findSimilarityCandidates(weakHash uint64, data []byte) []*ChunkHashInfo {
	cd.mu.RLock()
	defer cd.mu.RUnlock()

	var candidates []*ChunkHashInfo

	// Add weak hash candidates: a copy, which is sorted below (#2494). The
	// map's own slice was appended to, past its end, where the map's next
	// append to it would write too.
	if cd.config.EnableWeakHashing {
		candidates = append(candidates, lastStored(cd.weakHashMap[weakHash])...)
	}

	// Add size-based candidates
	if cd.config.EnableSimilarityDetection {
		candidates = append(candidates, cd.findSizeSimilarChunks(data)...)
	}

	slices.SortFunc(candidates, func(a, b *ChunkHashInfo) int { return cmp.Compare(a.seq, b.seq) })
	candidates = slices.CompactFunc(candidates, func(a, b *ChunkHashInfo) bool { return a == b })
	return candidates[max(len(candidates)-maxSimilarityCandidates, 0):]
}

// findSizeSimilarChunks finds chunks with similar sizes (±10%). #2494: by the
// sizes stored, not by each size in the range, which was 3.4M lookups for a
// 16 MiB part.
func (cd *ChunkDeduplicator) findSizeSimilarChunks(data []byte) []*ChunkHashInfo {
	sizeRange := int64(len(data))
	lowerBound := sizeRange - (sizeRange / 10)
	upperBound := sizeRange + (sizeRange / 10)

	var candidates []*ChunkHashInfo
	for size, chunks := range cd.sizeIndex {
		if size >= lowerBound && size <= upperBound {
			candidates = append(candidates, lastStored(chunks)...)
		}
	}
	return candidates
}

// lastStored is the maxSimilarityCandidates of an index's chunks stored
// last: each index holds its chunks in the order they were stored. #2530's
// review: each of 10,000 parts of a size were taken, and sorted, for 64.
func lastStored(chunks []*ChunkHashInfo) []*ChunkHashInfo {
	return chunks[max(len(chunks)-maxSimilarityCandidates, 0):]
}

// analyzeSimilarity analyzes similarity with candidate chunks, of a chunk of
// size bytes whose shingles' sketch is sketch.
func (cd *ChunkDeduplicator) analyzeSimilarity(size int64, sketch shingleSketch, candidates []*ChunkHashInfo, contentType string) (*ChunkHashInfo, float64) {
	if !cd.config.EnableSimilarityDetection || len(candidates) == 0 {
		return nil, 0.0
	}
	return cd.findMostSimilar(size, sketch, candidates, contentType)
}

// determineDeduplicationAction determines the appropriate deduplication action
func (cd *ChunkDeduplicator) determineDeduplicationAction(data []byte, sketch shingleSketch, strongHash string, weakHash uint64, contentType string, bestCandidate *ChunkHashInfo, bestSimilarity float64) *DeduplicationResult {
	// #2540: the chunk most like data is data, stored by a concurrent
	// store since it was found not stored. It was made a delta of itself.
	if bestCandidate != nil && bestCandidate.StrongHash == strongHash {
		return cd.duplicateOf(bestCandidate, data)
	}

	result := &DeduplicationResult{
		IsDuplicate:     false,
		SimilarityScore: bestSimilarity,
	}

	if bestSimilarity >= cd.config.SimilarityThreshold {
		cd.applySimilarityBasedAction(result, data, sketch, strongHash, bestCandidate, bestSimilarity)
	} else {
		result.RecommendedAction = ActionStore
	}

	// Store new chunk if needed
	if cd.shouldStoreChunk(result) {
		cd.storeChunkHash(data, sketch, strongHash, weakHash, contentType, result.DeltaParent)
	}

	return result
}

// applySimilarityBasedAction applies similarity-based deduplication action,
// to data, of hash strongHash, whose shingles' sketch is sketch.
func (cd *ChunkDeduplicator) applySimilarityBasedAction(result *DeduplicationResult, data []byte, sketch shingleSketch, strongHash string, bestCandidate *ChunkHashInfo, bestSimilarity float64) {
	result.IsSemanticDuplicate = true
	result.ExistingHash = bestCandidate.StrongHash

	if cd.deltaChildOf(bestCandidate, strongHash) {
		// The similarity itself, without the content type's bonus.
		alike := computeSimilarity(int64(len(data)), bestCandidate.Size, sketch, bestCandidate.sketch)
		deltaSize := estimateDeltaSize(len(data), alike)
		result.DeltaParent = bestCandidate.StrongHash
		result.DeltaSize = deltaSize
		result.BytesSaved = int64(len(data)) - deltaSize
		result.RecommendedAction = ActionDeltaCompress
	} else {
		result.BytesSaved = int64(float64(len(data)) * bestSimilarity)
		result.RecommendedAction = ActionSimilarityReplace
	}

	cd.recordSimilarityHit(bestCandidate)
	cd.touch(bestCandidate)
}

// deltaChildOf says whether a chunk of hash strongHash is delta compressed
// against candidate, the stored chunk most like it, and if so makes it one
// of candidate's delta children, of MaxDeltaChainLength at most. #2540: in
// one step, under cd.mu. The children were counted without it, while a
// concurrent store added one, and added at the store, so two workers that
// counted before either added one each did, past the cap.
func (cd *ChunkDeduplicator) deltaChildOf(candidate *ChunkHashInfo, strongHash string) bool {
	if !cd.config.EnableDeltaCompression {
		return false
	}
	cd.mu.Lock()
	defer cd.mu.Unlock()
	if slices.Contains(candidate.DeltaChildren, strongHash) {
		return true // a copy, at once, of a chunk made its child
	}
	if candidate.DeltaChildren == nil || len(candidate.DeltaChildren) >= cd.config.MaxDeltaChainLength {
		return false
	}
	candidate.DeltaChildren = append(candidate.DeltaChildren, strongHash)
	return true
}

// shouldStoreChunk determines if chunk should be stored. #2530's review: a
// chunk found similar is too. It holds its own bytes, under its own hash
// (#2449), and a copy of it found later wasn't found a duplicate.
func (cd *ChunkDeduplicator) shouldStoreChunk(result *DeduplicationResult) bool {
	switch result.RecommendedAction {
	case ActionStore, ActionDeltaCompress, ActionSimilarityReplace:
		return true
	}
	return false
}

// computeStrongHash computes a cryptographically strong hash of the data.
func (cd *ChunkDeduplicator) computeStrongHash(data []byte) string {
	hasher := sha256.New()
	hasher.Write(data)
	return hex.EncodeToString(hasher.Sum(nil))
}

// computeWeakHash computes a fast, weak hash for quick comparison.
func (cd *ChunkDeduplicator) computeWeakHash(data []byte) uint64 {
	return cd.rollingHasher.Hash(data)
}

// Hash computes a rolling hash for the given data.
func (rh *RollingHasher) Hash(data []byte) uint64 {
	if len(data) == 0 {
		return 0
	}

	var hash uint64 = 1 // Start with non-zero value

	// Use a simpler but more effective polynomial rolling hash
	for _, b := range data {
		hash = hash*rh.polynomial + uint64(b)
	}

	return hash
}

// findMostSimilar finds the most similar chunk from candidates, to a chunk of
// size bytes whose shingles' sketch is sketch.
func (cd *ChunkDeduplicator) findMostSimilar(size int64, sketch shingleSketch, candidates []*ChunkHashInfo, contentType string) (*ChunkHashInfo, float64) {
	var bestCandidate *ChunkHashInfo
	var bestSimilarity float64

	cd.duplicateStats.mu.Lock()
	cd.duplicateStats.SimilarityComputations += int64(len(candidates))
	cd.duplicateStats.mu.Unlock()

	for _, candidate := range candidates {
		// Content type matching bonus
		if cd.config.EnableContentAwareness && candidate.ContentType == contentType {
			similarity := computeSimilarity(size, candidate.Size, sketch, candidate.sketch)
			similarity *= 1.1 // 10% bonus for matching content type

			if similarity > bestSimilarity {
				bestSimilarity = similarity
				bestCandidate = candidate
			}
		} else if !cd.config.EnableContentAwareness {
			similarity := computeSimilarity(size, candidate.Size, sketch, candidate.sketch)
			if similarity > bestSimilarity {
				bestSimilarity = similarity
				bestCandidate = candidate
			}
		}
	}

	return bestCandidate, bestSimilarity
}

// computeSimilarity is the similarity of two chunks, of size1 and size2
// bytes, by their shingles' sketches: none if either has no bytes.
//
// #2494: it built a map of each chunk's shingles, one entry for each of its
// bytes, for each pair: 2.3 GiB and 40 s for two 16 MiB parts. And it took a
// copy of each stored chunk to do it.
func computeSimilarity(size1, size2 int64, a, b shingleSketch) float64 {
	if size1 == 0 || size2 == 0 {
		return 0.0
	}
	return a.similarity(b)
}

// sketchSize is how many hashes a shingle sketch keeps, at most: a
// similarity of 0.8 is estimated to within about 0.025 (its standard error,
// sqrt(0.8*0.2/256)), and the sketch takes 2 KiB.
const sketchSize = 256

// shingleSketch is a bottom-k MinHash sketch of a chunk's shingles, the
// hashes of each of its windows of RollingWindowSize bytes (#2494): the
// sketchSize least of them, distinct, ascending, each hash mixed so that the
// least are a uniform sample. complete says it holds every one, as it does
// for a chunk of sketchSize distinct shingles or fewer.
type shingleSketch struct {
	hashes   []uint64
	complete bool
}

// newShingleSketch is the sketch of data's shingles, of window bytes each.
// Each window's hash is the djb2 hash of its bytes, as the shingles' were,
// rolled from the one before.
func newShingleSketch(data []byte, window int) shingleSketch {
	sk := shingleSketch{complete: true}
	if window <= 0 || len(data) < window {
		return sk
	}
	// djb2 is 5381*33^w + the sum of data[i+j]*33^(w-1-j), mod 2^64.
	var top uint64 = 1 // 33^(w-1)
	for range window - 1 {
		top *= 33
	}
	base := 5381 * top * 33
	var sum uint64
	for _, b := range data[:window] {
		sum = sum*33 + uint64(b)
	}

	// A max-heap of the least hashes, and the set of them.
	heap := make([]uint64, 0, sketchSize)
	in := make(map[uint64]struct{}, sketchSize)
	add := func(h uint64) {
		if len(heap) == sketchSize && h >= heap[0] {
			if h > heap[0] {
				sk.complete = false // one more distinct hash
			}
			return
		}
		if _, ok := in[h]; ok {
			return
		}
		in[h] = struct{}{}
		heap = append(heap, h)
		for i := len(heap) - 1; i > 0 && heap[(i-1)/2] < heap[i]; i = (i - 1) / 2 {
			heap[i], heap[(i-1)/2] = heap[(i-1)/2], heap[i]
		}
		if len(heap) > sketchSize {
			sk.complete = false
			delete(in, heap[0])
			last := len(heap) - 1
			heap[0] = heap[last]
			heap = heap[:last]
			for i := 0; ; {
				big, l, r := i, 2*i+1, 2*i+2
				if l < last && heap[l] > heap[big] {
					big = l
				}
				if r < last && heap[r] > heap[big] {
					big = r
				}
				if big == i {
					break
				}
				heap[i], heap[big] = heap[big], heap[i]
				i = big
			}
		}
	}
	add(mix64(base + sum))
	for i := window; i < len(data); i++ {
		sum = (sum-uint64(data[i-window])*top)*33 + uint64(data[i])
		add(mix64(base + sum))
	}
	slices.Sort(heap)
	sk.hashes = heap
	return sk
}

// mix64 is SplitMix64's finalizer: a bijection, so distinct shingles keep
// distinct hashes, that spreads djb2's hashes uniformly.
func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

// similarity is the Jaccard similarity of the shingles of a and b: exactly,
// when each sketch holds all its chunk's, and otherwise estimated, as the
// share of the sketchSize least hashes of either that are in both. Two
// chunks with no shingle are alike, as they were (1.0).
func (a shingleSketch) similarity(b shingleSketch) float64 {
	if len(a.hashes) == 0 && len(b.hashes) == 0 {
		return 1.0
	}
	limit := sketchSize
	if a.complete && b.complete {
		limit = len(a.hashes) + len(b.hashes)
	}
	union, both := 0, 0
	for i, j := 0, 0; union < limit && (i < len(a.hashes) || j < len(b.hashes)); union++ {
		switch {
		case j == len(b.hashes) || (i < len(a.hashes) && a.hashes[i] < b.hashes[j]):
			i++
		case i == len(a.hashes) || b.hashes[j] < a.hashes[i]:
			j++
		default:
			both++
			i++
			j++
		}
	}
	return float64(both) / float64(union)
}

// estimateDeltaSize estimates the size of a delta of a chunk of size bytes
// against one it is similarity alike, from 0 to 1: the share of its bytes
// not alike, and 64 for the delta's metadata. #2494: it counted the bytes
// that differed, offset by offset, which took a copy of each stored chunk
// to compare with.
func estimateDeltaSize(size int, similarity float64) int64 {
	alike := min(max(similarity, 0), 1)
	return int64(math.Round((1-alike)*float64(size))) + 64
}

// storeChunkHash stores a new chunk hash in the deduplicator, with the sketch
// of its shingles, and no copy of its bytes (#2494). deltaChildOf made it a
// delta child of deltaParent, if it is one.
func (cd *ChunkDeduplicator) storeChunkHash(data []byte, sketch shingleSketch, strongHash string, weakHash uint64, contentType, deltaParent string) {
	cd.mu.Lock()
	defer cd.mu.Unlock()

	// #2540: a concurrent store of the same bytes stored them first. A
	// second chunk for them, which the map replaced the first with, left
	// the first in the lru and the indexes, which only the chunks the map
	// holds were counted in for the cap.
	if existing, ok := cd.chunkHashes[strongHash]; ok {
		cd.touchLocked(existing)
		return
	}

	now := time.Now()
	cd.stored++

	chunkInfo := &ChunkHashInfo{
		StrongHash:       strongHash,
		WeakHash:         weakHash,
		Size:             int64(len(data)),
		ContentType:      contentType,
		CreatedAt:        now,
		LastAccessedAt:   now,
		AccessCount:      1,
		DeltaParent:      deltaParent,
		DeltaChildren:    make([]string, 0),
		CompressionRatio: 1.0, // Will be updated later
		Entropy:          cd.calculateEntropy(data),
		sketch:           sketch,
		seq:              cd.stored,
	}

	// Store in main hash map
	cd.chunkHashes[strongHash] = chunkInfo
	cd.recentAccess[strongHash] = now
	chunkInfo.lru = cd.lru.PushFront(chunkInfo)

	// Update indexes
	cd.sizeIndex[chunkInfo.Size] = append(cd.sizeIndex[chunkInfo.Size], chunkInfo)
	if cd.config.EnableWeakHashing {
		cd.weakHashMap[weakHash] = append(cd.weakHashMap[weakHash], chunkInfo)
	}
	if cd.config.EnableContentAwareness {
		cd.contentIndex[contentType] = append(cd.contentIndex[contentType], chunkInfo)
	}

	// Cleanup if cache is too large. #2494: those expired went, and no
	// others, so the cap wasn't one: past it, the least recently stored or
	// found go too.
	if limit := cd.hashCacheLimit(); len(cd.chunkHashes) > limit {
		cd.cleanupOldEntries()
		cd.evictDownTo(limit)
	}
}

// hashCacheLimit is MaxHashCacheSize, or the default for one of 0 or less.
func (cd *ChunkDeduplicator) hashCacheLimit() int {
	if cd.config.MaxHashCacheSize > 0 {
		return cd.config.MaxHashCacheSize
	}
	return DefaultDeduplicationConfig().MaxHashCacheSize
}

// evictDownTo removes the chunks least recently stored or found until limit
// are kept. cd.mu is held. #2530's review: they were found by sorting each
// chunk stored, under the lock, for each store past the cap, 6-20 ms of it
// at 10,000. The lru has them in order.
func (cd *ChunkDeduplicator) evictDownTo(limit int) {
	for len(cd.chunkHashes) > limit {
		last := cd.lru.Back()
		if last == nil {
			return
		}
		cd.removeLocked(last.Value.(*ChunkHashInfo))
	}
}

// removeLocked removes a stored chunk from the maps, the indexes and the
// lru. cd.mu is held. The maps' entries for its hash go only if they are
// its: a hash has one chunk in the lru (#2540), but a chunk stored again
// after its eviction is another.
func (cd *ChunkDeduplicator) removeLocked(chunkInfo *ChunkHashInfo) {
	cd.removeFromSizeIndex(chunkInfo)
	cd.removeFromWeakHashMap(chunkInfo)
	cd.removeFromContentIndex(chunkInfo)
	if chunkInfo.lru != nil {
		cd.lru.Remove(chunkInfo.lru)
		chunkInfo.lru = nil
	}
	if cd.chunkHashes[chunkInfo.StrongHash] == chunkInfo {
		delete(cd.chunkHashes, chunkInfo.StrongHash)
		delete(cd.recentAccess, chunkInfo.StrongHash)
	}
}

// touch records that a stored chunk was found again, for the cap's order.
// #2494: under cd.mu, as the cap reads it; its fields were written under
// the stats' lock alone.
func (cd *ChunkDeduplicator) touch(chunkInfo *ChunkHashInfo) {
	cd.mu.Lock()
	defer cd.mu.Unlock()
	cd.touchLocked(chunkInfo)
}

// touchLocked is touch, with cd.mu held.
func (cd *ChunkDeduplicator) touchLocked(chunkInfo *ChunkHashInfo) {
	now := time.Now()
	chunkInfo.AccessCount++
	chunkInfo.LastAccessedAt = now
	if chunkInfo.lru != nil {
		cd.lru.MoveToFront(chunkInfo.lru)
	}
	if cd.chunkHashes[chunkInfo.StrongHash] == chunkInfo {
		cd.recentAccess[chunkInfo.StrongHash] = now
	}
}

// calculateEntropy calculates Shannon entropy of the data.
func (cd *ChunkDeduplicator) calculateEntropy(data []byte) float64 {
	if len(data) == 0 {
		return 0.0
	}

	// Count byte frequencies, in an array: a map took 10 ns a byte (#2494).
	var freq [256]int
	for _, b := range data {
		freq[b]++
	}

	// Calculate entropy
	entropy := 0.0
	length := float64(len(data))

	for _, count := range freq {
		if count > 0 {
			p := float64(count) / length
			entropy -= p * logBase2(p)
		}
	}

	return entropy
}

// logBase2 calculates log base 2 using the standard library math.Log.
func logBase2(x float64) float64 {
	if x <= 0 {
		return 0
	}
	return math.Log2(x)
}

// recordDuplicate records statistics for a duplicate chunk.
func (cd *ChunkDeduplicator) recordDuplicate(existing *ChunkHashInfo) {
	cd.duplicateStats.mu.Lock()
	defer cd.duplicateStats.mu.Unlock()

	cd.duplicateStats.DuplicateChunksFound++
	cd.duplicateStats.BytesSaved += existing.Size
	cd.duplicateStats.CacheHitRate = float64(cd.duplicateStats.DuplicateChunksFound) / float64(cd.duplicateStats.TotalChunksProcessed)
}

// recordSimilarityHit records statistics for a similarity match.
func (cd *ChunkDeduplicator) recordSimilarityHit(similar *ChunkHashInfo) {
	cd.duplicateStats.mu.Lock()
	defer cd.duplicateStats.mu.Unlock()

	cd.duplicateStats.SimilarChunksFound++
	cd.duplicateStats.DeltaCompressions++
}

// cleanupOldEntries removes the entries last stored or found longer than
// HashCacheExpirationTime ago. cd.mu is held. They are the lru's last, so
// it stops at the first that isn't (#2530's review): it read every entry,
// for each store past the cap.
func (cd *ChunkDeduplicator) cleanupOldEntries() {
	cutoff := time.Now().Add(-cd.config.HashCacheExpirationTime)
	for last := cd.lru.Back(); last != nil; last = cd.lru.Back() {
		chunkInfo := last.Value.(*ChunkHashInfo)
		if !chunkInfo.LastAccessedAt.Before(cutoff) {
			return
		}
		cd.removeLocked(chunkInfo)
	}
}

// removeFromSizeIndex removes a chunk from the size index.
func (cd *ChunkDeduplicator) removeFromSizeIndex(chunkInfo *ChunkHashInfo) {
	if chunks, exists := cd.sizeIndex[chunkInfo.Size]; exists {
		for i, chunk := range chunks {
			if chunk == chunkInfo {
				cd.sizeIndex[chunkInfo.Size] = append(chunks[:i], chunks[i+1:]...)
				break
			}
		}

		// Remove the slice if empty
		if len(cd.sizeIndex[chunkInfo.Size]) == 0 {
			delete(cd.sizeIndex, chunkInfo.Size)
		}
	}
}

// removeFromWeakHashMap removes a chunk from the weak hash map.
func (cd *ChunkDeduplicator) removeFromWeakHashMap(chunkInfo *ChunkHashInfo) {
	if chunks, exists := cd.weakHashMap[chunkInfo.WeakHash]; exists {
		for i, chunk := range chunks {
			if chunk == chunkInfo {
				cd.weakHashMap[chunkInfo.WeakHash] = append(chunks[:i], chunks[i+1:]...)
				break
			}
		}

		// Remove the slice if empty
		if len(cd.weakHashMap[chunkInfo.WeakHash]) == 0 {
			delete(cd.weakHashMap, chunkInfo.WeakHash)
		}
	}
}

// removeFromContentIndex removes a chunk from the content index.
func (cd *ChunkDeduplicator) removeFromContentIndex(chunkInfo *ChunkHashInfo) {
	if chunks, exists := cd.contentIndex[chunkInfo.ContentType]; exists {
		for i, chunk := range chunks {
			if chunk == chunkInfo {
				cd.contentIndex[chunkInfo.ContentType] = append(chunks[:i], chunks[i+1:]...)
				break
			}
		}

		// Remove the slice if empty
		if len(cd.contentIndex[chunkInfo.ContentType]) == 0 {
			delete(cd.contentIndex, chunkInfo.ContentType)
		}
	}
}

// GetStats returns current deduplication statistics.
func (cd *ChunkDeduplicator) GetStats() *DeduplicationStats {
	cd.duplicateStats.mu.RLock()
	defer cd.duplicateStats.mu.RUnlock()

	// Calculate deduplication ratio
	stats := &DeduplicationStats{
		TotalChunksProcessed:   cd.duplicateStats.TotalChunksProcessed,
		DuplicateChunksFound:   cd.duplicateStats.DuplicateChunksFound,
		SimilarChunksFound:     cd.duplicateStats.SimilarChunksFound,
		BytesSaved:             cd.duplicateStats.BytesSaved,
		AverageHashTime:        cd.duplicateStats.AverageHashTime,
		CacheHitRate:           cd.duplicateStats.CacheHitRate,
		WeakHashCollisions:     cd.duplicateStats.WeakHashCollisions,
		StrongHashCollisions:   cd.duplicateStats.StrongHashCollisions,
		SimilarityComputations: cd.duplicateStats.SimilarityComputations,
		DeltaCompressions:      cd.duplicateStats.DeltaCompressions,
	}

	if stats.TotalChunksProcessed > 0 {
		duplicateRate := float64(stats.DuplicateChunksFound+stats.SimilarChunksFound) / float64(stats.TotalChunksProcessed)
		stats.DeduplicationRatio = duplicateRate
	}

	return stats
}

// ClearCache clears all cached hash data.
func (cd *ChunkDeduplicator) ClearCache() {
	cd.mu.Lock()
	defer cd.mu.Unlock()

	cd.chunkHashes = make(map[string]*ChunkHashInfo)
	cd.sizeIndex = make(map[int64][]*ChunkHashInfo)
	cd.contentIndex = make(map[string][]*ChunkHashInfo)
	cd.recentAccess = make(map[string]time.Time)
	cd.weakHashMap = make(map[uint64][]*ChunkHashInfo)
	cd.lru = list.New()
}
