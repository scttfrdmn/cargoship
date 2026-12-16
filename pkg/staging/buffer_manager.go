package staging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"time"
)

// MinTargetChunkSizeMB is the smallest TargetChunkSizeMB a buffer pool, and
// so a staging buffer manager or a predictive stager, is made with: S3's
// minimum part size, 5 MiB, for every part but an upload's last (#2025).
const MinTargetChunkSizeMB = 5

// NewStagingBufferManager creates a new staging buffer manager. It refuses
// a config its buffer pool refuses (NewBufferPool), or with a negative
// StagingQueueDepth.
func NewStagingBufferManager(config *StagingConfig) (*StagingBufferManager, error) {
	pool, err := NewBufferPool(config)
	if err != nil {
		return nil, err
	}
	if config.StagingQueueDepth < 0 {
		return nil, fmt.Errorf("staging: a staging queue depth of %d is negative", config.StagingQueueDepth)
	}
	dedupeConfig := DefaultDeduplicationConfig()
	compressionConfig := DefaultAdaptiveCompressionConfig()
	ctx, cancel := context.WithCancel(context.Background())
	return &StagingBufferManager{
		bufferPool:          pool,
		activeBuffers:       make(map[string]*StagedChunk),
		stagingQueue:        make(chan *StagingRequest, config.StagingQueueDepth),
		memoryMonitor:       NewMemoryMonitor(config),
		deduplicator:        NewChunkDeduplicator(dedupeConfig),
		compressionSelector: NewAdaptiveCompressionSelector(compressionConfig),
		duplicateRefs:       make(map[string][]string),
		config:              config,
		ctx:                 ctx,
		cancel:              cancel,
	}, nil
}

// Start begins the staging buffer manager operations. They end when ctx
// does, or at Shutdown. #1991: ctx was ignored, so a stager's Stop, which
// cancels the context it starts its subsystems on, left these running.
// Start after the manager has ended starts nothing.
func (sbm *StagingBufferManager) Start(ctx context.Context) {
	// #1742: under mu, so the end's Wait counts these goroutines, or they
	// aren't started after it.
	sbm.mu.Lock()
	defer sbm.mu.Unlock()
	if sbm.stopped {
		return
	}

	// Start staging workers
	for i := 0; i < sbm.config.MaxConcurrentStaging; i++ {
		sbm.wg.Add(1)
		go func(workerID int) {
			defer sbm.wg.Done()
			sbm.stagingWorker(sbm.ctx, workerID)
		}(i)
	}

	// Start memory monitor
	sbm.wg.Add(1)
	go func() {
		defer sbm.wg.Done()
		sbm.memoryMonitor.Start(sbm.ctx)
	}()

	// Start cleanup routine
	sbm.wg.Add(1)
	go func() {
		defer sbm.wg.Done()
		sbm.cleanupLoop(sbm.ctx)
	}()

	// The end of ctx ends the manager. A ctx that has already ended runs
	// stop at once, on a goroutine of its own, and stop waits for mu, which
	// Start holds until it returns, so where this goes in Start doesn't
	// matter.
	context.AfterFunc(ctx, sbm.stop)
}

// StageChunk stages a chunk with the given boundary. It never waits: a full
// queue is an error. So is a request its buffer can't hold, a buffer_full
// StagingError: the bytes of the chunks it holds and of the requests it has
// taken but not stored, with this request's ExpectedSize, are over
// MaxBufferSizeMB (#2477). Once the manager has ended, by Shutdown or by the
// end of Start's context, it refuses the request with a shut_down
// StagingError.
// A request it queues has its Callback called once: by a worker, or, if no
// worker took it before the end, by the end, with a shut_down StagingError
// (#1742).
func (sbm *StagingBufferManager) StageChunk(req *StagingRequest, boundary ChunkBoundary) error {
	sbm.mu.Lock()
	defer sbm.mu.Unlock()
	if err := sbm.admitLocked(req); err != nil {
		return err
	}

	// Queue the staging request
	select {
	case sbm.stagingQueue <- req:
		sbm.taken += req.ExpectedSize
		return nil
	default:
		return &StagingError{
			Type:    "queue_full",
			Message: "could not queue staging request",
		}
	}
}

// admits is whether StageChunk would queue req now: nil, or the StagingError
// it would refuse it with (admitLocked). The stager asks before it analyzes
// a request's content, so a request refused doesn't read and keep its first
// 10 MiB first (the review of #2439, N4). It is a hint: StageChunk decides,
// under the same lock, when it queues.
func (sbm *StagingBufferManager) admits(req *StagingRequest) error {
	sbm.mu.Lock()
	defer sbm.mu.Unlock()
	return sbm.admitLocked(req)
}

// admitLocked is StageChunk's admission of req, with mu held: nil, or the
// StagingError it refuses req with, shut_down, invalid_request, buffer_full
// or queue_full.
func (sbm *StagingBufferManager) admitLocked(req *StagingRequest) error {
	// #1742: the end sets stopped under mu, so a request is either queued
	// before it, and then taken or failed, or refused here. The queue is
	// never closed: a send on it after Shutdown had closed it panicked.
	if sbm.stopped {
		return &StagingError{
			Type:    "shut_down",
			Message: "staging buffer manager is shut down",
		}
	}

	// #2477: a negative size panicked a worker's make, and would have
	// counted as bytes given back.
	if req.ExpectedSize < 0 {
		return &StagingError{
			Type:    "invalid_request",
			Message: fmt.Sprintf("a staging request's expected size of %d bytes is negative", req.ExpectedSize),
		}
	}

	// #2477: the request is refused for the bytes the manager holds, the
	// cap its config sets, not for the memory monitor's Alloc/Sys. That
	// ratio isn't memory pressure: a heap of large live buffers, staged
	// parts' own included, reads over the 0.8 threshold however much the
	// machine has free, so staging refused itself, sampled every 5 s.
	limit := int64(sbm.config.MaxBufferSizeMB) << 20
	if held := sbm.heldLocked(); held+sbm.taken+req.ExpectedSize > limit {
		return &StagingError{
			Type: "buffer_full",
			Message: fmt.Sprintf("the staging buffer holds at most %d MiB (MaxBufferSizeMB): %d bytes are staged or being staged, and this request's %d would take it over",
				sbm.config.MaxBufferSizeMB, held+sbm.taken, req.ExpectedSize),
			Details: map[string]interface{}{
				"held_bytes":    held,
				"taken_bytes":   sbm.taken,
				"request_bytes": req.ExpectedSize,
				"limit_bytes":   limit,
			},
		}
	}

	// Check if we have capacity
	if len(sbm.stagingQueue) >= cap(sbm.stagingQueue) {
		return &StagingError{
			Type:    "queue_full",
			Message: "staging queue is full",
			Details: map[string]interface{}{
				"queue_length": len(sbm.stagingQueue),
				"capacity":     cap(sbm.stagingQueue),
			},
		}
	}
	return nil
}

// GetStagedChunk retrieves a staged chunk for upload: the one last stored
// for a request of streamID (StagingRequest.StreamID), until it is released
// (#2025). With more than one worker (MaxConcurrentStaging), two requests
// of one stream are stored in the order their workers finish, not the order
// they were queued. A chunk the stream is staged again over is the
// manager's no longer, but its Data is left as it is for a caller that
// fetched it: only ReleaseStagedChunk recycles a chunk's buffer.
func (sbm *StagingBufferManager) GetStagedChunk(streamID string) (*StagedChunk, error) {
	sbm.mu.RLock()
	defer sbm.mu.RUnlock()

	chunk, exists := sbm.activeBuffers[streamID]
	if !exists {
		return nil, &StagingError{
			Type:    "chunk_not_found",
			Message: "staged chunk not found",
			Details: map[string]interface{}{
				"stream_id": streamID,
			},
		}
	}

	return chunk, nil
}

// ReleaseStagedChunk releases the chunk staged for streamID after upload,
// once it is consumed: the manager holds it no longer, and its buffer goes
// back to the pool (#2025). A stream with no chunk staged releases nothing.
func (sbm *StagingBufferManager) ReleaseStagedChunk(streamID string) {
	sbm.mu.Lock()
	defer sbm.mu.Unlock()
	sbm.releaseLocked(streamID, true)
}

// releaseLocked drops the chunk staged for streamID, if there is one, and
// its duplicate reference, and with recycle returns its buffer to the pool.
// Only a release the caller asks for recycles it: a chunk a re-stage of its
// stream replaces may still be read by a caller that fetched it, and a
// buffer the pool hands out again is written with another request's bytes
// (the #2429 review, I1). Nor is a buffer of bytes a duplicate shares
// recycled (#2449): another chunk has it, or a chunk dropped from the
// manager that a caller may still read does. Once no staged chunk has those
// bytes, a buffer of them is the pool's to recycle again. The caller holds
// sbm.mu.
func (sbm *StagingBufferManager) releaseLocked(streamID string, recycle bool) {
	chunk, exists := sbm.activeBuffers[streamID]
	if !exists {
		return
	}
	_, shared := sbm.sharedHashes[chunk.Hash]
	if recycle && chunk.Data != nil && !shared {
		sbm.bufferPool.ReturnBuffer(chunk.Data)
	}
	if chunk.Hash != "" {
		sbm.removeDuplicateReference(chunk.Hash, chunk.ID)
	}
	delete(sbm.activeBuffers, streamID)
	if shared && sbm.holderLocked(chunk.Hash) == nil {
		delete(sbm.sharedHashes, chunk.Hash)
	}
}

// heldLocked is the bytes the staged chunks hold, each buffer counted once:
// a duplicate shares the buffer of the chunk with its bytes (#2449, #2477).
// The caller holds sbm.mu.
func (sbm *StagingBufferManager) heldLocked() int64 {
	seen := make(map[*byte]struct{}, len(sbm.activeBuffers))
	var n int64
	for _, c := range sbm.activeBuffers {
		if len(c.Data) == 0 {
			continue
		}
		if _, dup := seen[&c.Data[0]]; dup {
			continue
		}
		seen[&c.Data[0]] = struct{}{}
		n += int64(len(c.Data))
	}
	return n
}

// untake gives back the bytes of a request StageChunk took that ended
// without a chunk stored (#2477). A stored one's bytes are given back as it
// is stored (storeChunk), under the lock that stores it, so no request is
// refused for bytes counted twice.
func (sbm *StagingBufferManager) untake(size int64) {
	sbm.mu.Lock()
	defer sbm.mu.Unlock()
	sbm.taken -= size
}

// holderLocked is a staged chunk that holds the bytes of hash, which a
// duplicate of them shares (the #2429 review, I1; #2449), or nil if none
// does. The caller holds sbm.mu.
func (sbm *StagingBufferManager) holderLocked(hash string) *StagedChunk {
	for _, c := range sbm.activeBuffers {
		if c.Data != nil && c.Hash == hash {
			return c
		}
	}
	return nil
}

// GetActiveCount returns the number of actively staged chunks.
func (sbm *StagingBufferManager) GetActiveCount() int {
	sbm.mu.RLock()
	defer sbm.mu.RUnlock()
	return len(sbm.activeBuffers)
}

// GetQueueLength returns the current staging queue length.
func (sbm *StagingBufferManager) GetQueueLength() int {
	return len(sbm.stagingQueue)
}

// GetUtilization returns the buffer utilization percentage.
func (sbm *StagingBufferManager) GetUtilization() float64 {
	sbm.mu.RLock()
	activeCount := len(sbm.activeBuffers)
	sbm.mu.RUnlock()

	if sbm.config.TargetChunkSizeMB <= 0 { // #2025: no constructor makes one
		return 0
	}
	maxBuffers := sbm.config.MaxBufferSizeMB / sbm.config.TargetChunkSizeMB
	if maxBuffers <= 0 {
		return 0
	}

	return float64(activeCount) / float64(maxBuffers)
}

// CleanupExpired removes expired staged chunks.
func (sbm *StagingBufferManager) CleanupExpired() {
	sbm.mu.Lock()
	defer sbm.mu.Unlock()

	now := time.Now()
	expiration := time.Minute * 10 // 10 minute expiration

	for streamID, chunk := range sbm.activeBuffers {
		if now.Sub(chunk.StagedAt) > expiration {
			sbm.releaseLocked(streamID, true)
		}
	}
}

// AdjustBufferSizes adjusts buffer allocation based on memory pressure.
func (sbm *StagingBufferManager) AdjustBufferSizes() {
	usage := sbm.memoryMonitor.GetUsage()

	// If memory usage is high, trigger garbage collection
	if usage > sbm.config.GCTriggerThreshold {
		runtime.GC()
	}

	// Adjust buffer pool size based on memory pressure
	if usage > sbm.config.MemoryPressureThreshold {
		sbm.bufferPool.ReduceSize()
	} else if usage < sbm.config.MemoryPressureThreshold*0.5 {
		sbm.bufferPool.IncreaseSize()
	}
}

// stagingWorker processes staging requests until ctx ends. The queue is
// never closed (#1742), so a request it takes is never nil; the end fails
// each request no worker took.
func (sbm *StagingBufferManager) stagingWorker(ctx context.Context, workerID int) {
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-sbm.stagingQueue:
			sbm.processStagingRequest(req, workerID)
		}
	}
}

// processStagingRequest processes a single staging request.
func (sbm *StagingBufferManager) processStagingRequest(req *StagingRequest, workerID int) {
	// Get buffer from pool
	buffer := sbm.bufferPool.GetBuffer(req.ExpectedSize)
	if buffer == nil {
		// Failed to get buffer
		sbm.untake(req.ExpectedSize)
		if req.Callback != nil {
			req.Callback(nil, &StagingError{
				Type:    "buffer_allocation_failed",
				Message: "could not allocate staging buffer",
			})
		}
		return
	}

	// Read data into buffer. #2439: up to ExpectedSize bytes, however many
	// reads that takes. A single Read may return fewer bytes than asked, as
	// a pipe's, a network body's, or the stager's analyzed bytes and then
	// the rest do, and the chunk held only those. A reader that ends sooner
	// gives a shorter chunk; one with no bytes at all fails the request.
	bytesRead, err := readPart(req.Reader, buffer)
	if err != nil {
		sbm.bufferPool.ReturnBuffer(buffer)
		sbm.untake(req.ExpectedSize)
		if req.Callback != nil {
			req.Callback(nil, err)
		}
		return
	}

	// Trim buffer to actual size
	actualData := buffer[:bytesRead]

	// Perform deduplication analysis
	dedupeResult := sbm.deduplicator.AnalyzeChunk(actualData, req.ContentType)

	// Create staged chunk
	chunk := &StagedChunk{
		ID:                  fmt.Sprintf("%s-%d-%d", req.StreamID, workerID, time.Now().UnixNano()),
		StreamID:            req.StreamID,
		CompressedSize:      bytesRead,
		UncompressedSize:    bytesRead, // Will be updated by compression analysis
		StagedAt:            time.Now(),
		ContentType:         req.ContentType,
		IsDuplicate:         dedupeResult.IsDuplicate,
		DuplicateHash:       dedupeResult.ExistingHash,
		SimilarityScore:     dedupeResult.SimilarityScore,
		DeltaParent:         dedupeResult.DeltaParent,
		BytesSaved:          dedupeResult.BytesSaved,
		DeduplicationAction: dedupeResult.RecommendedAction,
	}

	// Handle deduplication result
	switch dedupeResult.RecommendedAction {
	case ActionStore:
		// Store full chunk data
		chunk.Data = actualData
		chunk.Hash = sbm.deduplicator.computeStrongHash(actualData)

	case ActionDuplicate:
		chunk.Hash = dedupeResult.ExistingHash
		// Share the buffer of the chunk that holds these bytes, while one
		// does. The deduplicator remembers bytes a released chunk held, so a
		// stream released and staged again with them, or one whose chunk
		// holding them expired, has no other: it holds them itself (the
		// #2429 review, I1). The store decides it again, and shares it
		// (storeChunk).
		sbm.mu.RLock()
		held := sbm.holderLocked(chunk.Hash) != nil
		sbm.mu.RUnlock()
		if !held {
			holdOwnBytes(chunk, actualData)
		}

	case ActionDeltaCompress:
		// Store delta-compressed data (simplified implementation)
		chunk.Data = actualData
		chunk.Hash = sbm.deduplicator.computeStrongHash(actualData)
		chunk.CompressedSize = int(dedupeResult.DeltaSize)

	case ActionSimilarityReplace:
		// #2449: a reference to the similar chunk names other bytes than
		// these, which nothing would hold, and nothing resolves one to
		// them: store them, as a plain store does.
		holdOwnBytes(chunk, actualData)
		chunk.Hash = sbm.deduplicator.computeStrongHash(actualData)
	}

	for {
		// Analyze content for additional metadata if we have data
		if chunk.Data != nil {
			sbm.analyzeChunkContent(chunk)
		}

		// Always select compression algorithm (even for duplicates for compatibility)
		sbm.selectOptimalCompression(chunk, req)
		if sbm.beforeStore != nil {
			sbm.beforeStore()
		}
		own := chunk.Data != nil // the chunk holds its request's buffer
		stored, ok := sbm.storeChunk(req.StreamID, chunk, req.ExpectedSize)
		if ok {
			// #2449: the buffer goes back to the pool only once the chunk
			// that doesn't hold it is stored: until then, it is the bytes
			// the chunk holds if the chunk holding them is released.
			if stored != chunk || !own {
				sbm.bufferPool.ReturnBuffer(buffer)
			}
			chunk = stored
			break
		}
		// The chunk that held its bytes was released since it was decided
		// (#2449): it holds them itself, and is analyzed as a chunk that
		// does.
		holdOwnBytes(chunk, actualData)
	}

	// Notify completion
	if req.Callback != nil {
		req.Callback(chunk, nil)
	}
}

// maxEmptyReads is how many reads in a row readPart takes that return no
// bytes and no error before it gives up with io.ErrNoProgress, as bufio does.
const maxEmptyReads = 100

// readPart reads r into buf until buf is full or r ends, however many reads
// that takes (#2439), and returns how many bytes it read. A reader that ends,
// io.EOF, before buf is full gives fewer; one that ends before any byte is
// io.EOF. Any other error is r's, the bytes before it included: one r returns
// as io.ErrUnexpectedEOF too, which io.ReadFull would return for a reader
// that merely ended short.
func readPart(r io.Reader, buf []byte) (int, error) {
	n, empty := 0, 0
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		switch {
		case errors.Is(err, io.EOF):
			if n == 0 {
				return 0, io.EOF
			}
			return n, nil
		case err != nil:
			return n, err
		case m > 0:
			empty = 0
		default:
			if empty++; empty >= maxEmptyReads {
				return n, io.ErrNoProgress
			}
		}
	}
	return n, nil
}

// storeChunk stores chunk under streamID, its request's StreamID, which
// GetStagedChunk and ReleaseStagedChunk name it by (#2025); its own ID no
// caller knows before it is staged. It returns the chunk the stream then
// has, and false, storing nothing, for a duplicate with no Data whose bytes
// no staged chunk holds any more: one released, or expired, since the
// duplicate was decided (#2449). Whether one does is decided under the lock
// the store holds, so no release comes in between. A duplicate shares the
// buffer of a chunk that does, as its Data, so its stream has its bytes
// however long that chunk stays (#2449); releaseLocked recycles no buffer
// chunks share.
//
// A chunk staged for the stream before is dropped, not left behind until it
// expires, but its buffer isn't recycled: a caller that fetched it may still
// read it. The same bytes staged again for the stream keep its chunk, which
// holds them, rather than replace it with a reference to itself, which would
// hold nothing once it was dropped (the #2429 review, I1). The stream has a
// copy of it, staged as of now, so CleanupExpired counts its expiry from the
// re-stage (#2449); the chunk a caller fetched is left as it is.
//
// A chunk stored gives back taken, the bytes StageChunk took for its
// request (#2477): the bytes the chunk holds count from now on instead.
func (sbm *StagingBufferManager) storeChunk(streamID string, chunk *StagedChunk, taken int64) (*StagedChunk, bool) {
	sbm.mu.Lock()
	defer sbm.mu.Unlock()
	if chunk.Data == nil {
		if old := sbm.activeBuffers[streamID]; old != nil && old.Data != nil && old.Hash == chunk.Hash {
			kept := *old
			kept.StagedAt = chunk.StagedAt
			sbm.activeBuffers[streamID] = &kept
			sbm.taken -= taken
			return &kept, true
		}
		holder := sbm.holderLocked(chunk.Hash)
		if holder == nil {
			return nil, false
		}
		chunk.Data = holder.Data
		if sbm.sharedHashes == nil {
			sbm.sharedHashes = make(map[string]struct{})
		}
		sbm.sharedHashes[chunk.Hash] = struct{}{}
		sbm.duplicateRefs[chunk.Hash] = append(sbm.duplicateRefs[chunk.Hash], chunk.ID)
		sbm.sharedChunks++
		sbm.bytesShared += int64(len(chunk.Data))
	}
	sbm.releaseLocked(streamID, false)
	sbm.activeBuffers[streamID] = chunk
	sbm.taken -= taken
	return chunk, true
}

// holdOwnBytes makes chunk hold data, its request's bytes, as a plain store
// does: it is no duplicate of, or reference to, another chunk (the #2429
// review, I1; #2449).
func holdOwnBytes(chunk *StagedChunk, data []byte) {
	chunk.Data = data
	chunk.IsDuplicate, chunk.DuplicateHash, chunk.BytesSaved = false, "", 0
	chunk.DeduplicationAction = ActionStore
}

// analyzeChunkContent analyzes chunk content for metadata.
func (sbm *StagingBufferManager) analyzeChunkContent(chunk *StagedChunk) {
	// Calculate entropy
	entropy := NewEntropyCalculator().CalculateEntropy(chunk.Data)
	chunk.Entropy = entropy

	// Estimate compression ratio based on entropy
	chunk.CompressionRatio = sbm.estimateCompressionRatio(entropy, chunk.ContentType)

	// Estimate compressed size
	chunk.CompressedSize = int(float64(len(chunk.Data)) * chunk.CompressionRatio)
}

// estimateCompressionRatio estimates compression ratio from entropy and content type.
func (sbm *StagingBufferManager) estimateCompressionRatio(entropy float64, contentType string) float64 {
	// Base ratio from entropy
	baseRatio := 1.0 - (entropy / 8.0)

	// Adjust by content type
	switch contentType {
	case "text":
		baseRatio *= 0.3
	case "image":
		baseRatio *= 0.9
	case "compressed":
		baseRatio *= 0.95
	case "binary":
		baseRatio *= 0.6
	default:
		baseRatio *= 0.5
	}

	// Ensure reasonable bounds
	if baseRatio < 0.1 {
		baseRatio = 0.1
	}
	if baseRatio > 0.9 {
		baseRatio = 0.9
	}

	return baseRatio
}

// selectOptimalCompression selects the optimal compression algorithm for a chunk.
func (sbm *StagingBufferManager) selectOptimalCompression(chunk *StagedChunk, req *StagingRequest) {
	// Create content profile
	contentProfile := &ContentProfile{
		ContentType:     chunk.ContentType,
		Size:            int64(len(chunk.Data)),
		Entropy:         chunk.Entropy,
		Compressibility: 1.0 - chunk.CompressionRatio,
		Patterns:        []ContentPattern{}, // Could be enhanced with pattern detection
		Metadata: map[string]interface{}{
			"duplicate":        chunk.IsDuplicate,
			"similarity_score": chunk.SimilarityScore,
		},
	}

	// Use network condition from request or create default
	networkCondition := req.NetworkCondition
	if networkCondition == nil {
		networkCondition = &NetworkCondition{
			BandwidthMBps: 10.0, // Default bandwidth
			LatencyMs:     50.0, // Default latency
			Reliability:   0.95, // Default reliability
		}
	}

	// Create compression context
	context := &CompressionContext{
		FileName:          req.StreamID,
		FileExtension:     sbm.getFileExtension(req.StreamID),
		FileSize:          int64(len(chunk.Data)),
		SystemLoad:        sbm.getSystemLoad(),
		AvailableMemoryMB: sbm.getAvailableMemoryMB(),
		Priority:          req.Priority,
	}

	// Get compression decision
	decision, err := sbm.compressionSelector.SelectCompressionAlgorithm(contentProfile, networkCondition, context)
	if err != nil {
		// Fall back to default algorithm
		chunk.SelectedAlgorithm = "zstd"
		return
	}

	// Store compression decision
	chunk.SelectedAlgorithm = decision.SelectedAlgorithm
	chunk.CompressionSettings = decision.RecommendedSettings
	chunk.CompressionDecision = decision

	// Update compression ratio estimate based on selected algorithm
	if decision.PredictedPerformance != nil {
		chunk.CompressionRatio = decision.PredictedPerformance.EstimatedCompressionRatio
		chunk.CompressedSize = int(float64(len(chunk.Data)) * chunk.CompressionRatio)
	}
}

// getFileExtension extracts file extension from filename.
func (sbm *StagingBufferManager) getFileExtension(filename string) string {
	for i := len(filename) - 1; i >= 0; i-- {
		if filename[i] == '.' {
			return filename[i:]
		}
	}
	return ""
}

// getSystemLoad returns current system load (simplified implementation).
func (sbm *StagingBufferManager) getSystemLoad() float64 {
	// Simple approximation based on active buffers
	sbm.mu.RLock()
	activeCount := len(sbm.activeBuffers)
	sbm.mu.RUnlock()

	maxActive := sbm.config.MaxConcurrentStaging * 10
	if maxActive == 0 {
		maxActive = 100
	}

	load := float64(activeCount) / float64(maxActive)
	if load > 1.0 {
		load = 1.0
	}

	return load
}

// getAvailableMemoryMB returns available memory in MB (simplified implementation).
func (sbm *StagingBufferManager) getAvailableMemoryMB() int64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	// Estimate available memory based on system stats
	allocatedMB := int64(m.Sys / 1024 / 1024)
	totalEstimate := allocatedMB * 4 // Rough estimate
	availableMB := totalEstimate - allocatedMB

	if availableMB < 256 {
		availableMB = 256 // Minimum
	}

	return availableMB
}

// cleanupLoop runs periodic cleanup operations.
func (sbm *StagingBufferManager) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sbm.CleanupExpired()
			sbm.AdjustBufferSizes()
		}
	}
}

// BufferPool manages a pool of reusable buffers.
type BufferPool struct {
	buffers    [][]byte
	maxBuffers int
	bufferSize int
	mu         sync.Mutex
}

// NewBufferPool creates a new buffer pool of buffers of
// config.TargetChunkSizeMB, as many as config.MaxBufferSizeMB holds. It
// refuses a chunk size under MinTargetChunkSizeMB, S3's minimum part size,
// and a negative MaxBufferSizeMB: a chunk size under 1 MiB, 0 included,
// divided by zero, and a negative pool size panicked (#2025).
func NewBufferPool(config *StagingConfig) (*BufferPool, error) {
	if config.TargetChunkSizeMB < MinTargetChunkSizeMB {
		return nil, fmt.Errorf("staging: a target chunk size of %d MiB is under S3's 5 MiB minimum part size", config.TargetChunkSizeMB)
	}
	if config.MaxBufferSizeMB < 0 {
		return nil, fmt.Errorf("staging: a buffer size of %d MiB is negative", config.MaxBufferSizeMB)
	}
	bufferSize := config.TargetChunkSizeMB * 1024 * 1024
	maxBuffers := config.MaxBufferSizeMB / config.TargetChunkSizeMB

	return &BufferPool{
		buffers:    make([][]byte, 0, maxBuffers),
		maxBuffers: maxBuffers,
		bufferSize: bufferSize,
	}, nil
}

// GetBuffer gets a buffer from the pool or allocates a new one.
func (bp *BufferPool) GetBuffer(size int64) []byte {
	bp.mu.Lock()
	defer bp.mu.Unlock()

	// Try to reuse existing buffer
	if len(bp.buffers) > 0 {
		buffer := bp.buffers[len(bp.buffers)-1]
		bp.buffers = bp.buffers[:len(bp.buffers)-1]

		// Resize if needed
		if int64(len(buffer)) < size {
			return make([]byte, size)
		}

		return buffer[:size]
	}

	// Allocate new buffer
	return make([]byte, size)
}

// ReturnBuffer returns a buffer to the pool.
func (bp *BufferPool) ReturnBuffer(buffer []byte) {
	bp.mu.Lock()
	defer bp.mu.Unlock()

	// Only return if we have space and buffer is reasonable size
	if len(bp.buffers) < bp.maxBuffers && len(buffer) >= bp.bufferSize/2 {
		// Reset buffer
		if cap(buffer) >= bp.bufferSize {
			bp.buffers = append(bp.buffers, buffer[:bp.bufferSize])
		}
	}
	// Otherwise let it be garbage collected
}

// ReduceSize reduces the buffer pool size.
func (bp *BufferPool) ReduceSize() {
	bp.mu.Lock()
	defer bp.mu.Unlock()

	// Remove half the buffers
	if len(bp.buffers) > 2 {
		newSize := len(bp.buffers) / 2
		bp.buffers = bp.buffers[:newSize]
	}
}

// IncreaseSize increases the buffer pool size.
func (bp *BufferPool) IncreaseSize() {
	bp.mu.Lock()
	defer bp.mu.Unlock()

	// Pre-allocate some buffers if we have room
	for len(bp.buffers) < bp.maxBuffers/2 {
		buffer := make([]byte, bp.bufferSize)
		bp.buffers = append(bp.buffers, buffer)
	}
}

// MemoryMonitor monitors system memory usage.
type MemoryMonitor struct {
	config           *StagingConfig
	currentUsage     float64
	lastUpdate       time.Time
	pressureDetected bool
	mu               sync.RWMutex

	// Issue #142: Goroutine lifecycle management
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewMemoryMonitor creates a new memory monitor.
func NewMemoryMonitor(config *StagingConfig) *MemoryMonitor {
	ctx, cancel := context.WithCancel(context.Background())
	return &MemoryMonitor{
		config:     config,
		lastUpdate: time.Now(),
		ctx:        ctx,
		cancel:     cancel,
	}
}

// Start begins memory monitoring.
func (mm *MemoryMonitor) Start(ctx context.Context) {
	mm.wg.Add(1)
	defer mm.wg.Done()

	ticker := time.NewTicker(time.Second * 5)
	defer ticker.Stop()

	for {
		select {
		case <-mm.ctx.Done():
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			mm.updateMemoryUsage()
		}
	}
}

// updateMemoryUsage updates the current memory usage statistics.
func (mm *MemoryMonitor) updateMemoryUsage() {
	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)

	mm.mu.Lock()
	defer mm.mu.Unlock()

	// Calculate memory usage ratio
	totalMemory := memStats.Sys
	usedMemory := memStats.Alloc

	if totalMemory > 0 {
		mm.currentUsage = float64(usedMemory) / float64(totalMemory)
	}

	// Update pressure detection
	mm.pressureDetected = mm.currentUsage > mm.config.MemoryPressureThreshold
	mm.lastUpdate = time.Now()
}

// GetUsage returns the current memory usage ratio.
func (mm *MemoryMonitor) GetUsage() float64 {
	mm.mu.RLock()
	defer mm.mu.RUnlock()
	return mm.currentUsage
}

// IsUnderPressure says whether the last sample read the heap over
// MemoryPressureThreshold. That ratio, Alloc/Sys, isn't memory pressure, and
// StageChunk doesn't refuse a request on it (#2477). Nothing in the stager
// reads this: AdjustBufferSizes, which sizes the buffer pool, reads the
// ratio itself (GetUsage).
func (mm *MemoryMonitor) IsUnderPressure() bool {
	mm.mu.RLock()
	defer mm.mu.RUnlock()
	return mm.pressureDetected
}

// Shutdown gracefully shuts down the memory monitor (Issue #142).
func (mm *MemoryMonitor) Shutdown() error {
	// Cancel context to signal all goroutines to stop
	mm.cancel()

	// Wait for all goroutines to complete
	mm.wg.Wait()

	return nil
}

// GetDeduplicationStats returns current deduplication statistics: the
// deduplicator's, of the chunks it analyzed, but with the savings,
// BytesSaved and DeduplicationRatio, of the duplicates the manager stores
// sharing another chunk's bytes. A chunk the deduplicator found a duplicate
// of bytes no staged chunk holds, or similar to another, is stored with
// bytes of its own, and saves none (#2449).
func (sbm *StagingBufferManager) GetDeduplicationStats() *DeduplicationStats {
	stats := sbm.deduplicator.GetStats()
	sbm.mu.RLock()
	shared, saved := sbm.sharedChunks, sbm.bytesShared
	sbm.mu.RUnlock()
	stats.BytesSaved = saved
	stats.DeduplicationRatio = 0
	if stats.TotalChunksProcessed > 0 {
		stats.DeduplicationRatio = float64(shared) / float64(stats.TotalChunksProcessed)
	}
	return stats
}

// removeDuplicateReference removes a chunk ID from duplicate references.
func (sbm *StagingBufferManager) removeDuplicateReference(hash, chunkID string) {
	if refs, exists := sbm.duplicateRefs[hash]; exists {
		// Remove the specific chunk ID
		for i, ref := range refs {
			if ref == chunkID {
				sbm.duplicateRefs[hash] = append(refs[:i], refs[i+1:]...)
				break
			}
		}

		// Clean up empty reference lists
		if len(sbm.duplicateRefs[hash]) == 0 {
			delete(sbm.duplicateRefs, hash)
		}
	}
}

// GetDuplicateReferenceCount returns the number of staged duplicates that
// share the bytes of hash.
func (sbm *StagingBufferManager) GetDuplicateReferenceCount(hash string) int {
	sbm.mu.RLock()
	defer sbm.mu.RUnlock()

	if refs, exists := sbm.duplicateRefs[hash]; exists {
		return len(refs)
	}
	return 0
}

// ClearDeduplicationCache clears the deduplication cache.
func (sbm *StagingBufferManager) ClearDeduplicationCache() {
	sbm.deduplicator.ClearCache()
}

// GetCompressionSelector returns the adaptive compression selector.
func (sbm *StagingBufferManager) GetCompressionSelector() *AdaptiveCompressionSelector {
	return sbm.compressionSelector
}

// LearnFromCompressionResult learns from actual compression results.
func (sbm *StagingBufferManager) LearnFromCompressionResult(result *CompressionResult) {
	sbm.compressionSelector.LearnFromCompressionResult(result)
}

// GetAlgorithmPerformance returns performance statistics for a compression algorithm.
func (sbm *StagingBufferManager) GetAlgorithmPerformance(algorithm string) *AlgorithmPerformance {
	return sbm.compressionSelector.GetAlgorithmPerformance(algorithm)
}

// GetCompressionProfile returns the compression profile for a content type.
func (sbm *StagingBufferManager) GetCompressionProfile(contentType string) *CompressionProfile {
	return sbm.compressionSelector.GetCompressionProfile(contentType)
}

// UpdateCompressionRule updates or adds a compression rule for a file extension.
func (sbm *StagingBufferManager) UpdateCompressionRule(extension string, rule *CompressionRule) {
	sbm.compressionSelector.UpdateCompressionRule(extension, rule)
}

// ClearCompressionHistory clears compression performance history.
func (sbm *StagingBufferManager) ClearCompressionHistory() {
	sbm.compressionSelector.ClearPerformanceHistory()
}

// Shutdown gracefully shuts down the staging buffer manager (Issue #142).
// When it returns, the manager's goroutines have ended, and each request no
// worker took has had its Callback called with a shut_down StagingError.
// StageChunk then refuses new requests (#1742). Shutdown can be called more
// than once, and after Start's context has ended. A request's Callback must
// not call it.
func (sbm *StagingBufferManager) Shutdown() error {
	sbm.stop()
	return nil
}

// stop ends the manager, once, for Shutdown or for the end of Start's
// context. #1742: Shutdown closed the queue, so a StageChunk after it, or a
// second Shutdown, panicked. A request queued after Start's context ended
// was never taken, so its Callback was never called.
func (sbm *StagingBufferManager) stop() {
	sbm.stopOnce.Do(func() {
		sbm.mu.Lock()
		sbm.stopped = true
		sbm.mu.Unlock()

		sbm.cancel()
		sbm.wg.Wait()

		// No worker is left, and StageChunk queues no more.
		for {
			select {
			case req := <-sbm.stagingQueue:
				sbm.untake(req.ExpectedSize)
				if req.Callback != nil {
					req.Callback(nil, &StagingError{
						Type:    "shut_down",
						Message: "staging buffer manager shut down before staging the chunk",
					})
				}
			default:
				return
			}
		}
	})
}
