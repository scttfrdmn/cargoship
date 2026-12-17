/*
Package staging implements predictive chunk staging for optimal transfer performance.

This module provides intelligent chunk boundary prediction, staging buffer management,
and performance-driven pre-computation of optimal chunk boundaries while uploads are in progress.
*/
package staging

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

// PredictiveStager manages predictive chunk staging for optimal upload performance.
type PredictiveStager struct {
	chunkPredictor    *ChunkBoundaryPredictor
	stagingBuffer     *StagingBufferManager
	networkMonitor    *NetworkConditionMonitor
	performanceEngine *PerformancePredictor
	config            *StagingConfig
	mu                sync.RWMutex
	active            bool
	ctx               context.Context
	cancel            context.CancelFunc
}

// StagingConfig configures predictive chunk staging behavior.
type StagingConfig struct {
	// Buffer management
	//
	// MaxBufferSizeMB is the most MiB of bytes a staging buffer manager
	// holds at once: the chunks it has staged, the bytes a duplicate shares
	// counted once, and the requests it has taken and not yet stored.
	// StageChunk refuses a request that would take it over (#2477). It
	// also sizes the pool of idle buffers kept for reuse, up to
	// MaxBufferSizeMB / TargetChunkSizeMB of them, which is on top of it: the
	// cap counts the bytes staged, not the idle buffers kept for them.
	MaxBufferSizeMB      int `yaml:"max_buffer_size_mb" json:"max_buffer_size_mb"`
	TargetChunkSizeMB    int `yaml:"target_chunk_size_mb" json:"target_chunk_size_mb"`
	MaxConcurrentStaging int `yaml:"max_concurrent_staging" json:"max_concurrent_staging"`
	StagingQueueDepth    int `yaml:"staging_queue_depth" json:"staging_queue_depth"`

	// Prediction parameters
	ContentAnalysisWindow   int           `yaml:"content_analysis_window" json:"content_analysis_window"`
	NetworkPredictionWindow time.Duration `yaml:"network_prediction_window" json:"network_prediction_window"`
	ChunkBoundaryLookahead  int           `yaml:"chunk_boundary_lookahead" json:"chunk_boundary_lookahead"`

	// Performance tuning
	EnableAdaptiveSizing    bool `yaml:"enable_adaptive_sizing" json:"enable_adaptive_sizing"`
	EnableContentAnalysis   bool `yaml:"enable_content_analysis" json:"enable_content_analysis"`
	EnableNetworkPrediction bool `yaml:"enable_network_prediction" json:"enable_network_prediction"`

	// Memory management
	//
	// MemoryPressureThreshold is a hint for the size of the pool of idle
	// buffers: while the memory monitor reads the heap over it, the pool
	// keeps fewer (AdjustBufferSizes). No request is refused on it (#2477):
	// what the monitor reads, Alloc/Sys, is how much of the memory the Go
	// runtime holds is live, and a heap of large live buffers, as staged
	// parts are, reads high however much memory the machine has free.
	MemoryPressureThreshold float64 `yaml:"memory_pressure_threshold" json:"memory_pressure_threshold"`
	GCTriggerThreshold      float64 `yaml:"gc_trigger_threshold" json:"gc_trigger_threshold"`
}

// DefaultStagingConfig returns sensible defaults for predictive staging.
func DefaultStagingConfig() *StagingConfig {
	return &StagingConfig{
		MaxBufferSizeMB:         256,              // 256MB staging buffer
		TargetChunkSizeMB:       32,               // 32MB target chunks
		MaxConcurrentStaging:    4,                // 4 concurrent staging operations
		StagingQueueDepth:       8,                // 8 chunks in staging queue
		ContentAnalysisWindow:   16,               // Analyze 16KB windows
		NetworkPredictionWindow: time.Second * 30, // 30s prediction window
		ChunkBoundaryLookahead:  3,                // Look ahead 3 chunks
		EnableAdaptiveSizing:    true,
		EnableContentAnalysis:   true,
		EnableNetworkPrediction: true,
		MemoryPressureThreshold: 0.8, // 80% memory usage threshold
		GCTriggerThreshold:      0.9, // 90% trigger GC
	}
}

// ChunkBoundaryPredictor analyzes content to predict optimal chunk boundaries.
type ChunkBoundaryPredictor struct {
	contentAnalyzer  *ContentAnalyzer
	boundaryDetector *BoundaryDetector
	compressionRatio *CompressionRatioPredictor
	historicalData   *ChunkPerformanceHistory
	config           *StagingConfig
	mu               sync.RWMutex
}

// ContentAnalyzer analyzes content patterns for boundary prediction.
type ContentAnalyzer struct {
	entropyCalculator *EntropyCalculator
	patternDetector   *ContentPatternDetector
	typeClassifier    *ContentTypeClassifier
	windowBuffer      []byte
	analysisWindow    int
}

// BoundaryDetector identifies optimal chunk boundaries based on content characteristics.
type BoundaryDetector struct {
	compressionThresholds map[string]float64 // Content type -> compression ratio threshold
	sizeTargets           map[string]int     // Content type -> optimal size
	alignmentRules        *AlignmentRules    // File boundary alignment rules
}

// CompressionRatioPredictor predicts compression efficiency for different boundary choices.
type CompressionRatioPredictor struct {
	compressionStats map[string]*CompressionStats // Algorithm -> stats
	contentPatterns  map[string]float64           // Pattern -> predicted ratio
	historicalData   *CompressionHistory
	mu               sync.RWMutex
}

// StagingBufferManager manages memory buffers for chunk staging.
type StagingBufferManager struct {
	bufferPool          *BufferPool
	activeBuffers       map[string]*StagedChunk
	stagingQueue        chan *StagingRequest
	memoryMonitor       *MemoryMonitor
	deduplicator        *ChunkDeduplicator
	compressionSelector *AdaptiveCompressionSelector
	duplicateRefs       map[string][]string // Hash -> list of chunk IDs that reference this hash
	config              *StagingConfig
	mu                  sync.RWMutex

	// sharedHashes are the hashes of the bytes a duplicate shares the
	// buffer of: no buffer of them is recycled while a staged chunk has
	// them (#2449). A hash stays while any staged chunk has its bytes, its
	// holder included, long after its duplicates are gone. That is on
	// purpose: a duplicate dropped from the manager that a caller fetched
	// may still read the holder's buffer, and the cost is buffers the pool
	// doesn't get back, not a leak. sharedChunks and bytesShared count the
	// duplicates stored sharing one, and their bytes: the savings
	// GetDeduplicationStats reports. All are under mu.
	sharedHashes map[string]struct{}
	sharedChunks int64
	bytesShared  int64

	// Issue #142: Goroutine lifecycle management
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// stopped refuses new requests once the manager ends (#1742). It is set
	// under mu, which StageChunk holds as it queues. stopOnce ends it once.
	stopped  bool
	stopOnce sync.Once

	// taken is the bytes of the requests StageChunk has taken, queued or on
	// a worker, and not yet stored or failed (#2477). StageChunk counts
	// them, with the bytes the staged chunks hold, against MaxBufferSizeMB.
	// It is under mu.
	taken int64

	// beforeStore, when set, runs in a worker once its request's chunk is
	// decided and before it is stored, so a test can release a chunk in
	// between (#2449).
	beforeStore func()
}

// StagedChunk represents a chunk that has been pre-processed and staged.
type StagedChunk struct {
	ID string
	// StreamID is the StreamID of the request it was staged for, which the
	// buffer manager keeps it under (#2025).
	StreamID string
	// Data is the chunk's bytes. Any chunk's Data may be shared (#2449): a
	// duplicate's (IsDuplicate) is the buffer of a staged chunk with the
	// same bytes, so that chunk's Data is shared too, as is the Data of a
	// chunk its stream was staged again over with the same bytes. Read it;
	// don't write to it.
	Data                []byte
	CompressedSize      int
	UncompressedSize    int
	CompressionRatio    float64
	Boundary            ChunkBoundary
	PredictedUploadTime time.Duration
	StagedAt            time.Time
	ContentType         string
	Entropy             float64
	// Deduplication fields
	Hash                string
	IsDuplicate         bool
	DuplicateHash       string
	SimilarityScore     float64
	DeltaParent         string
	BytesSaved          int64
	DeduplicationAction DeduplicationAction

	// Adaptive compression fields
	SelectedAlgorithm   string
	CompressionSettings *CompressionSettings
	CompressionDecision *CompressionDecision
}

// ChunkBoundary defines the boundaries and characteristics of a chunk.
type ChunkBoundary struct {
	StartOffset       int64
	EndOffset         int64
	Size              int64
	AlignedWithFile   bool
	CompressionScore  float64
	PredictedRatio    float64
	OptimalForNetwork bool
}

// StagingRequest represents a request to stage chunks predictively.
type StagingRequest struct {
	// StreamID names the request's chunk in the manager that stages it
	// (GetStagedChunk, ReleaseStagedChunk). A request for a stream that
	// has a chunk staged replaces that chunk. So requests that share a
	// manager, such as two uploads' parts, need stream IDs of their own
	// (#2449).
	StreamID         string
	Reader           io.Reader
	ExpectedSize     int64
	ContentType      string
	NetworkCondition *NetworkCondition
	Priority         int
	Callback         func(*StagedChunk, error)
}

// NetworkConditionMonitor tracks and predicts network conditions.
type NetworkConditionMonitor struct {
	currentCondition *NetworkCondition
	conditionHistory []*NetworkCondition
	trendAnalyzer    *NetworkTrendAnalyzer
	predictor        *NetworkPredictor
	updateInterval   time.Duration
	predictionWindow time.Duration
	mu               sync.RWMutex

	// Issue #142: Goroutine lifecycle management
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// PerformancePredictor predicts upload performance based on chunk characteristics and network conditions.
type PerformancePredictor struct {
	performanceModel  *PerformanceModel
	historicalData    *ChunkPerformanceHistory
	networkIntegrator *NetworkPerformanceIntegrator
	contentAnalyzer   *ContentPerformanceAnalyzer
	predictionCache   map[string]*PerformancePrediction
	cacheExpiry       time.Duration
	mu                sync.RWMutex

	// Issue #142: Goroutine lifecycle management
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// PerformancePrediction represents predicted performance for a chunk.
type PerformancePrediction struct {
	EstimatedUploadTime    time.Duration
	PredictedThroughput    float64
	SuccessProbability     float64
	OptimalChunkSize       int64
	RecommendedCompression string
	NetworkSuitability     float64
	Confidence             float64
	GeneratedAt            time.Time
}

// ChunkPerformanceHistory maintains historical performance data for learning.
type ChunkPerformanceHistory struct {
	performanceRecords map[string][]*ChunkPerformanceRecord
	aggregatedStats    map[string]*AggregatedStats
	maxHistorySize     int
	learningEnabled    bool
	mu                 sync.RWMutex
}

// ChunkPerformanceRecord records the actual performance of an uploaded chunk.
type ChunkPerformanceRecord struct {
	ChunkID          string
	Size             int64
	CompressionRatio float64
	UploadTime       time.Duration
	ThroughputMBps   float64
	NetworkCondition *NetworkCondition
	Success          bool
	ErrorType        string
	Timestamp        time.Time
}

// NewPredictiveStager creates a new predictive chunk stager, on
// DefaultStagingConfig when config is nil. It refuses a config its staging
// buffer manager refuses (NewStagingBufferManager), such as a
// TargetChunkSizeMB under MinTargetChunkSizeMB (#2025).
func NewPredictiveStager(ctx context.Context, config *StagingConfig) (*PredictiveStager, error) {
	if config == nil {
		config = DefaultStagingConfig()
	}
	// The #2429 review, N1: the content analyzer's window is made this size,
	// which panics when negative, and its read of a request takes nothing
	// for ever when it is 0.
	if config.ContentAnalysisWindow <= 0 {
		return nil, fmt.Errorf("staging: a content analysis window of %d KiB isn't positive", config.ContentAnalysisWindow)
	}
	stagingBuffer, err := NewStagingBufferManager(config)
	if err != nil {
		return nil, err
	}

	stagingCtx, cancel := context.WithCancel(ctx)

	ps := &PredictiveStager{
		chunkPredictor:    NewChunkBoundaryPredictor(config),
		stagingBuffer:     stagingBuffer,
		networkMonitor:    NewNetworkConditionMonitor(config),
		performanceEngine: NewPerformancePredictor(config),
		config:            config,
		active:            false,
		ctx:               stagingCtx,
		cancel:            cancel,
	}

	return ps, nil
}

// Start begins the predictive staging system.
func (ps *PredictiveStager) Start() error {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	if ps.active {
		return nil // Already active
	}

	ps.active = true

	// Start subsystems
	go ps.networkMonitor.Start(ps.ctx)
	go ps.stagingBuffer.Start(ps.ctx)
	go ps.performanceEngine.Start(ps.ctx)

	// Start main staging loop
	go ps.stagingLoop(ps.ctx)

	return nil
}

// Stop gracefully shuts down the predictive staging system.
func (ps *PredictiveStager) Stop() error {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	if !ps.active {
		return nil // Already stopped
	}

	ps.active = false
	ps.cancel()

	return nil
}

// analysisBufferSize is the bytes the content analysis reads of a request of
// expected bytes, at most, with windows of windowKiB: all of them, or the
// window that takes it over maxContentAnalysisBytes and those before it
// (AnalyzeContent).
func analysisBufferSize(expected int64, windowKiB int) int {
	return int(min(max(expected, 0), maxContentAnalysisBytes+int64(windowKiB)<<10))
}

// StageChunks stages chunks predictively based on current content and network conditions.
func (ps *PredictiveStager) StageChunks(req *StagingRequest) error {
	ps.mu.RLock()
	active := ps.active
	ps.mu.RUnlock()

	if !active {
		return &StagingError{
			Type:    "stager_inactive",
			Message: "predictive stager is not active",
		}
	}

	// The review of #2439, N4: a request the buffer would refuse is refused
	// before its content is read and kept for the analysis.
	if err := ps.stagingBuffer.admits(req); err != nil {
		return err
	}

	// #2498: EnableContentAnalysis was never read, so each part was
	// analysed, its first 10 MiB or so read here, whatever the caller set.
	// With it off, the part isn't read until a staging worker stages it,
	// with no predicted boundary: StageChunk doesn't use one.
	if !ps.config.EnableContentAnalysis {
		return ps.stagingBuffer.StageChunk(req, ChunkBoundary{})
	}

	// Analyze content for optimal boundaries. #2439: the analysis reads the
	// request's reader, up to its first maxContentAnalysisBytes and a window
	// more (AnalyzeContent), and the chunk is staged from the bytes it read
	// and then the rest. It was staged from the rest only, so it lost those
	// bytes, and a part of 10 MiB or less wasn't staged. The buffer is sized
	// for them (the review of #2439, N1): grown from empty, it doubled to
	// 16 MiB for a large part, allocating about 32 MiB on the way.
	var analyzed bytes.Buffer
	analyzed.Grow(analysisBufferSize(req.ExpectedSize, ps.config.ContentAnalysisWindow))
	boundaries, err := ps.chunkPredictor.PredictBoundaries(io.TeeReader(req.Reader, &analyzed), req.ContentType,
		req.ExpectedSize)
	if err != nil {
		return err
	}
	staged := *req
	staged.Reader = io.MultiReader(&analyzed, req.Reader)
	req = &staged

	// Get current network condition
	networkCondition := ps.networkMonitor.GetCurrentCondition()

	// Predict performance for each boundary option
	predictions := make([]*PerformancePrediction, len(boundaries))
	for i, boundary := range boundaries {
		prediction, err := ps.performanceEngine.PredictPerformance(boundary, networkCondition)
		if err != nil {
			continue // Skip failed predictions
		}
		predictions[i] = prediction
	}

	// Select optimal boundary based on predictions
	optimalBoundary := ps.selectOptimalBoundary(boundaries, predictions)

	// Stage the chunk with optimal boundary
	return ps.stagingBuffer.StageChunk(req, optimalBoundary)
}

// GetStagedChunk retrieves the chunk staged for streamID for upload
// (StagingBufferManager.GetStagedChunk).
func (ps *PredictiveStager) GetStagedChunk(streamID string) (*StagedChunk, error) {
	return ps.stagingBuffer.GetStagedChunk(streamID)
}

// ReleaseStagedChunk releases the chunk staged for streamID once it is
// consumed (StagingBufferManager.ReleaseStagedChunk, #2025).
func (ps *PredictiveStager) ReleaseStagedChunk(streamID string) {
	ps.stagingBuffer.ReleaseStagedChunk(streamID)
}

// UpdatePerformance updates the performance history with actual upload results.
func (ps *PredictiveStager) UpdatePerformance(chunkID string, record *ChunkPerformanceRecord) {
	ps.performanceEngine.UpdateHistory(chunkID, record)
}

// GetMetrics returns current staging performance metrics.
func (ps *PredictiveStager) GetMetrics() *StagingMetrics {
	return &StagingMetrics{
		ActiveChunks:       ps.stagingBuffer.GetActiveCount(),
		StagingQueueLength: ps.stagingBuffer.GetQueueLength(),
		BufferUtilization:  ps.stagingBuffer.GetUtilization(),
		PredictionAccuracy: ps.performanceEngine.GetAccuracy(),
		NetworkCondition:   ps.networkMonitor.GetCurrentCondition(),
		LastUpdate:         time.Now(),
	}
}

// stagingLoop runs the main predictive staging coordination loop.
func (ps *PredictiveStager) stagingLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ps.performStagingOptimizations()
		}
	}
}

// performStagingOptimizations performs periodic staging optimizations.
func (ps *PredictiveStager) performStagingOptimizations() {
	// Update network predictions
	ps.networkMonitor.UpdatePredictions()

	// Cleanup expired staged chunks
	ps.stagingBuffer.CleanupExpired()

	// Update performance models
	ps.performanceEngine.UpdateModels()

	// Adjust buffer sizes based on memory pressure
	ps.stagingBuffer.AdjustBufferSizes()
}

// selectOptimalBoundary selects the best chunk boundary based on predictions.
func (ps *PredictiveStager) selectOptimalBoundary(boundaries []ChunkBoundary, predictions []*PerformancePrediction) ChunkBoundary {
	if len(boundaries) == 0 {
		return ChunkBoundary{}
	}

	bestScore := -1.0
	bestIndex := 0

	for i, prediction := range predictions {
		if prediction == nil {
			continue
		}

		// Calculate composite score
		score := ps.calculateBoundaryScore(boundaries[i], prediction)
		if score > bestScore {
			bestScore = score
			bestIndex = i
		}
	}

	return boundaries[bestIndex]
}

// calculateBoundaryScore calculates a score for a boundary/prediction combination.
func (ps *PredictiveStager) calculateBoundaryScore(boundary ChunkBoundary, prediction *PerformancePrediction) float64 {
	// Weight factors for scoring
	throughputWeight := 0.4
	reliabilityWeight := 0.3
	compressionWeight := 0.2
	networkWeight := 0.1

	// Normalize scores to 0-1 range
	throughputScore := prediction.PredictedThroughput / 100.0 // Assume 100 MB/s max
	reliabilityScore := prediction.SuccessProbability
	compressionScore := boundary.CompressionScore
	networkScore := prediction.NetworkSuitability

	// Calculate weighted score
	score := (throughputScore * throughputWeight) +
		(reliabilityScore * reliabilityWeight) +
		(compressionScore * compressionWeight) +
		(networkScore * networkWeight)

	// Apply confidence multiplier
	score *= prediction.Confidence

	return score
}

// StagingMetrics provides metrics for staging performance monitoring.
type StagingMetrics struct {
	ActiveChunks       int
	StagingQueueLength int
	BufferUtilization  float64
	PredictionAccuracy float64
	NetworkCondition   *NetworkCondition
	LastUpdate         time.Time
}

// StagingError represents errors in the staging system.
type StagingError struct {
	Type    string
	Message string
	Details map[string]interface{}
}

func (e *StagingError) Error() string {
	return e.Type + ": " + e.Message
}
