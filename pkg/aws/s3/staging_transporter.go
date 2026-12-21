package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/s3optimization"
	"github.com/scttfrdmn/cargoship/pkg/staging"
)

// StagingTransporter extends the basic S3 transporter with predictive staging capabilities.
type StagingTransporter struct {
	*Transporter
	stagingSystem        *staging.PredictiveStager
	optimizedTransporter *OptimizedTransporter // Enhanced with S3 optimization
	config               *StagingConfig
	logger               *slog.Logger

	// stopped says Stop was called. The transporter still uploads, each
	// part directly: its stager refuses every part once stopped (#2510's
	// review).
	stopped atomic.Bool

	// staged says the stager has taken a part, of any upload (#2510's
	// round-2 review). Until it has, a refusal of the cap or the queue
	// being full isn't load: staging has staged nothing.
	staged atomic.Bool
}

// StagingConfig configures the staging-enhanced S3 transporter.
type StagingConfig struct {
	EnableStaging       bool                   `yaml:"enable_staging" json:"enable_staging"`
	EnableNetworkAdapt  bool                   `yaml:"enable_network_adapt" json:"enable_network_adapt"`
	EnableOptimization  bool                   `yaml:"enable_optimization" json:"enable_optimization"` // New: Enable S3 optimization
	OptimizationConfig  *s3optimization.Config `yaml:"optimization_config" json:"optimization_config"` // New: S3 optimization config
	StageAheadChunks    int                    `yaml:"stage_ahead_chunks" json:"stage_ahead_chunks"`
	MaxStagingMemoryMB  int                    `yaml:"max_staging_memory_mb" json:"max_staging_memory_mb"`
	NetworkMonitoringHz float64                `yaml:"network_monitoring_hz" json:"network_monitoring_hz"`
}

// NewStagingTransporter creates a new staging-enhanced S3 transporter.
func NewStagingTransporter(ctx context.Context, client *s3.Client, s3Config awsconfig.S3Config, stagingConfig *StagingConfig, logger *slog.Logger) (*StagingTransporter, error) {
	// Create base transporter
	baseTransporter := NewTransporter(client, s3Config)

	if stagingConfig == nil {
		stagingConfig = DefaultStagingConfig()
	}

	if logger == nil {
		logger = slog.Default()
	}

	st := &StagingTransporter{
		Transporter: baseTransporter,
		config:      stagingConfig,
		logger:      logger,
	}

	// Initialize optimized transporter if enabled
	if stagingConfig.EnableOptimization {
		optimizedTransporter, err := NewOptimizedTransporter(ctx, client, s3Config, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to create optimized transporter: %w", err)
		}
		st.optimizedTransporter = optimizedTransporter

		logger.Info("staging transporter with S3 optimization enabled",
			"optimization_enabled", true,
			"bbr_enabled", stagingConfig.OptimizationConfig != nil && stagingConfig.OptimizationConfig.EnableBBR,
			"cubic_enabled", stagingConfig.OptimizationConfig != nil && stagingConfig.OptimizationConfig.EnableCUBIC)
	}

	// Initialize staging system if enabled
	if stagingConfig.EnableStaging {
		// #2025: the stager's chunk size is the part size in whole MiB, and
		// a part size under 1 MiB, 0 included, divided by zero.
		if s3Config.MultipartChunkSize < minStagedPartSize {
			return nil, fmt.Errorf("staging: a part size of %d bytes is under S3's 5 MiB minimum part size", s3Config.MultipartChunkSize)
		}
		// #2481: the stager refuses a part that would take what it holds
		// over its cap (#2477), so with a cap under one part, 0 included,
		// every full part was refused: staging was accepted, and none of
		// them staged.
		if int64(stagingConfig.MaxStagingMemoryMB)<<20 < s3Config.MultipartChunkSize {
			return nil, fmt.Errorf("staging: a staging cap of %d MiB (MaxStagingMemoryMB) is under one %d-byte part, so no part would be staged",
				stagingConfig.MaxStagingMemoryMB, s3Config.MultipartChunkSize)
		}
		// #2510's review: the stager's queue holds StageAheadChunks*2
		// requests, and it runs a worker for each of Concurrency. A 0 in
		// either, as a field left unset is, was taken as it was. With a
		// queue of none, each part was refused queue_full; with no worker,
		// the parts queued were never staged, and their buffers were held
		// until Stop. A 0 takes a default, as the basic path's
		// transfermanager takes 5 for a Concurrency of 0. Under 0 is refused.
		stageAhead, workers := stagingConfig.StageAheadChunks, s3Config.Concurrency
		if stageAhead < 0 {
			return nil, fmt.Errorf("staging: a StageAheadChunks of %d is under 0", stageAhead)
		}
		if workers < 0 {
			return nil, fmt.Errorf("staging: a concurrency of %d is under 0", workers)
		}
		if stageAhead == 0 {
			stageAhead = defaultStageAheadChunks
		}
		if workers == 0 {
			workers = defaultStagingWorkers
		}
		stagingSystemConfig := &staging.StagingConfig{
			MaxBufferSizeMB:         stagingConfig.MaxStagingMemoryMB,
			TargetChunkSizeMB:       int(s3Config.MultipartChunkSize / (1024 * 1024)),
			MaxConcurrentStaging:    workers,
			StagingQueueDepth:       stageAhead * 2,
			ContentAnalysisWindow:   16, // 16KB analysis windows
			NetworkPredictionWindow: time.Second * 30,
			ChunkBoundaryLookahead:  stageAhead,
			EnableAdaptiveSizing:    stagingConfig.EnableNetworkAdapt,
			EnableContentAnalysis:   true,
			EnableNetworkPrediction: stagingConfig.EnableNetworkAdapt,
			MemoryPressureThreshold: 0.8,
			GCTriggerThreshold:      0.9,
		}

		var err error
		st.stagingSystem, err = st.initializeStagingSystem(ctx, stagingSystemConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize staging system: %w", err)
		}

		logger.Info("staging-enhanced S3 transporter initialized",
			"staging_enabled", true,
			"max_staging_memory_mb", stagingConfig.MaxStagingMemoryMB,
			"stage_ahead_chunks", stageAhead,
			"staging_workers", workers)
	} else {
		logger.Info("staging-enhanced S3 transporter initialized", "staging_enabled", false)
	}

	return st, nil
}

// defaultStageAheadChunks is the StageAheadChunks a staging transporter
// takes for 0, and DefaultStagingConfig's.
const defaultStageAheadChunks = 3

// defaultStagingWorkers is the staging workers a staging transporter runs
// for a Concurrency of 0: transfermanager's default concurrency, which the
// basic path takes for 0.
const defaultStagingWorkers = 5

// DefaultStagingConfig returns default staging configuration.
func DefaultStagingConfig() *StagingConfig {
	return &StagingConfig{
		EnableStaging:       true,
		EnableNetworkAdapt:  true,
		StageAheadChunks:    defaultStageAheadChunks,
		MaxStagingMemoryMB:  256, // 256MB staging buffer
		NetworkMonitoringHz: 0.2, // Monitor every 5 seconds
	}
}

// UploadWithStaging uploads an archive using predictive staging for optimal performance.
func (st *StagingTransporter) UploadWithStaging(ctx context.Context, archive Archive) (*UploadResult, error) {
	if !st.config.EnableStaging || st.stagingSystem == nil {
		// Use optimized transporter if available, otherwise fall back to regular upload
		if st.config.EnableOptimization && st.optimizedTransporter != nil {
			st.logger.Debug("using optimized transporter for non-staged upload", "key", archive.Key)
			return st.optimizedTransporter.Upload(ctx, &archive)
		}
		return st.Upload(ctx, archive)
	}

	st.logger.Debug("starting staged upload",
		"key", archive.Key,
		"size", archive.Size,
		"compression_type", archive.CompressionType)

	startTime := time.Now()

	// Create staged upload context
	uploadCtx := &StagedUploadContext{
		Archive:      archive,
		StartTime:    startTime,
		TotalSize:    archive.Size,
		UploadedSize: 0,
		ChunkCount:   0,
		Errors:       make([]error, 0),
		NetworkMetrics: &NetworkMetrics{
			StartTime: startTime,
		},
	}

	// Perform staging-optimized upload
	result, err := st.performStagedUpload(ctx, uploadCtx)
	if err != nil {
		st.logger.Error("staged upload failed",
			"key", archive.Key,
			"error", err,
			"chunks_uploaded", uploadCtx.ChunkCount,
			"uploaded_size", uploadCtx.UploadedSize)
		return nil, err
	}

	// Update staging system with performance data
	st.updateStagingPerformance(uploadCtx, result)

	st.logger.Info("staged upload completed",
		"key", archive.Key,
		"duration", result.Duration,
		"throughput_mbps", result.Throughput,
		"chunks", uploadCtx.ChunkCount,
		"staging_efficiency", st.calculateStagingEfficiency(uploadCtx))

	return result, nil
}

// minStagedPartSize is the smallest part size a staging transporter with
// staging on is made with: S3's minimum for every part but the last (#2025).
const minStagedPartSize = staging.MinTargetChunkSizeMB << 20

// initializeStagingSystem initializes the predictive staging system.
func (st *StagingTransporter) initializeStagingSystem(ctx context.Context, config *staging.StagingConfig) (*staging.PredictiveStager, error) {
	stager, err := staging.NewPredictiveStager(ctx, config)
	if err != nil {
		return nil, err
	}

	if err := stager.Start(); err != nil {
		return nil, fmt.Errorf("failed to start staging system: %w", err)
	}

	return stager, nil
}

// performStagedUpload performs the actual upload with staging optimization.
func (st *StagingTransporter) performStagedUpload(ctx context.Context, uploadCtx *StagedUploadContext) (*UploadResult, error) {
	// Optimize storage class
	storageClass := st.optimizeStorageClass(uploadCtx.Archive)

	// For small files, use regular upload
	if uploadCtx.TotalSize < int64(st.config.MaxStagingMemoryMB/4*1024*1024) {
		return st.uploadSmallFile(ctx, uploadCtx, storageClass)
	}

	// For large files, use multipart upload with staging
	return st.uploadLargeFileWithStaging(ctx, uploadCtx, storageClass)
}

// uploadSmallFile uploads small files without staging overhead.
func (st *StagingTransporter) uploadSmallFile(ctx context.Context, uploadCtx *StagedUploadContext, storageClass types.StorageClass) (*UploadResult, error) {
	st.logger.Debug("uploading small file without staging", "size", uploadCtx.TotalSize)

	// Use optimized transporter if available for 4.6x performance improvement
	if st.config.EnableOptimization && st.optimizedTransporter != nil {
		st.logger.Debug("using optimized transporter for small file", "key", uploadCtx.Archive.Key)
		return st.optimizedTransporter.Upload(ctx, &uploadCtx.Archive)
	}

	// Fall back to regular upload for small files
	return st.Upload(ctx, uploadCtx.Archive)
}

// createMultipartUploadInput builds the CreateMultipartUpload request for a
// staged upload. Tags, storage class, metadata and SSE are fixed here: the parts
// and the Complete call can't set them (#1077).
func (st *StagingTransporter) createMultipartUploadInput(archive Archive, storageClass types.StorageClass) *s3.CreateMultipartUploadInput {
	in := &s3.CreateMultipartUploadInput{
		Bucket:       aws.String(st.Transporter.config.Bucket),
		Key:          aws.String(archive.Key),
		StorageClass: storageClass,
		Metadata:     st.buildMetadata(archive),
	}
	if archive.Tagging != "" {
		in.Tagging = aws.String(archive.Tagging)
	}
	if st.Transporter.config.KMSKeyID != "" {
		in.ServerSideEncryption = types.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(st.Transporter.config.KMSKeyID)
	}
	return in
}

// uploadLargeFileWithStaging uploads large files using predictive staging.
func (st *StagingTransporter) uploadLargeFileWithStaging(ctx context.Context, uploadCtx *StagedUploadContext, storageClass types.StorageClass) (*UploadResult, error) {
	st.logger.Debug("uploading large file with staging", "size", uploadCtx.TotalSize)

	createResp, err := st.client.CreateMultipartUpload(ctx, st.createMultipartUploadInput(uploadCtx.Archive, storageClass))
	if err != nil {
		return nil, fmt.Errorf("failed to create multipart upload: %w", err)
	}

	uploadID := aws.ToString(createResp.UploadId)
	uploadCtx.UploadID = uploadID

	st.logger.Debug("created multipart upload", "upload_id", uploadID)

	// Upload parts with staging
	completedParts, err := st.uploadPartsWithStaging(ctx, uploadCtx)
	if err != nil {
		// Abort multipart upload on error
		if abortErr := st.abortMultipartUpload(ctx, uploadCtx.Archive.Key, uploadID); abortErr != nil {
			st.logger.Error("failed to abort multipart upload", "upload_id", uploadID, "error", abortErr)
		}
		return nil, fmt.Errorf("failed to upload parts: %w", err)
	}

	// Complete multipart upload
	completeResp, err := st.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   aws.String(st.Transporter.config.Bucket),
		Key:      aws.String(uploadCtx.Archive.Key),
		UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: completedParts,
		},
	})
	if err != nil {
		if abortErr := st.abortMultipartUpload(ctx, uploadCtx.Archive.Key, uploadID); abortErr != nil {
			st.logger.Error("failed to abort multipart upload", "upload_id", uploadID, "error", abortErr)
		}
		return nil, fmt.Errorf("failed to complete multipart upload: %w", err)
	}

	duration := time.Since(uploadCtx.StartTime)
	// #2611: of the bytes the parts sent; TotalSize is archive.Size, which a
	// streamed body doesn't have.
	throughput := float64(uploadCtx.UploadedSize) / duration.Seconds() / (1024 * 1024) // MB/s

	return &UploadResult{
		Location:     aws.ToString(completeResp.Location),
		Key:          uploadCtx.Archive.Key,
		ETag:         aws.ToString(completeResp.ETag),
		UploadID:     uploadID,
		Duration:     duration,
		Throughput:   throughput,
		StorageClass: storageClass,
	}, nil
}

// uploadPartsWithStaging uploads multipart chunks using predictive staging.
func (st *StagingTransporter) uploadPartsWithStaging(ctx context.Context, uploadCtx *StagedUploadContext) (_ []types.CompletedPart, err error) {
	var completedParts []types.CompletedPart
	partNumber := int32(1)
	partSize := st.Transporter.config.MultipartChunkSize

	// #2481: a part the stager refuses is uploaded directly. A refusal is
	// routine when the cap is full, as it is while other uploads' parts are
	// staged and uploading, and a WARN for each part was a line per part. Each
	// is logged at Debug, and the upload logs them once, when it ends.
	var refusals stagingRefusals
	defer func() {
		refusals.nothingStaged, refusals.stopped = !st.staged.Load(), st.stopped.Load()
		refusals.log(st.logger, uploadCtx.Archive.Key, uploadCtx.UploadID, err)
	}()

	for last := false; !last; {
		// #2020: a part is filled before it is uploaded, and only the last
		// may be short. A Read may return fewer bytes than asked, and its
		// last ones together with io.EOF, so a part per Read gave S3 parts
		// under its 5 MiB minimum and lost an archive's final bytes.
		//
		// #1742: each part has a buffer of its own. The part's staging
		// request goes on reading it on a staging worker after StageChunks
		// returns, so reading the next part into a shared buffer raced it.
		//
		// A part size of 0 fills nothing, so the loop ends at once and the
		// size check below fails the upload; it doesn't upload empty parts
		// for ever, as io.ReadFull's (0, nil) did. A transporter with one
		// isn't made: NewStagingTransporter refuses a part size under 5 MiB
		// (#2025).
		buffer := make([]byte, partSize)
		n, ended, err := fillPart(uploadCtx.Archive.Reader, buffer)
		if err != nil {
			return nil, fmt.Errorf("failed to read chunk: %w", err)
		}
		if n == 0 {
			break
		}
		last = ended

		chunkData := buffer[:n]

		// Stage and upload chunk. #2449: the transporter's uploads share its
		// stager, so the part is named by its multipart upload as well as by
		// its key and number, or two uploads of one key staged each part
		// under one name, and released each other's.
		streamID := fmt.Sprintf("%s/%s-part-%d", uploadCtx.UploadID, uploadCtx.Archive.Key, partNumber)
		part := newStagedPart(func() { st.stagingSystem.ReleaseStagedChunk(streamID) })
		stagingReq := &staging.StagingRequest{
			StreamID:         streamID,
			Reader:           &ChunkReader{data: chunkData},
			ExpectedSize:     int64(n),
			ContentType:      st.classifyContentType(uploadCtx.Archive.CompressionType),
			NetworkCondition: st.getCurrentNetworkCondition(),
			Priority:         int(partNumber), // Earlier parts have higher priority
			Callback:         func(*staging.StagedChunk, error) { part.done() },
		}

		// Stage chunk predictively. #2510's review: a stopped stager refuses
		// every part, so a transporter used after Stop doesn't ask it. A
		// part it takes says it stages (#2510's round-2 review).
		refusals.parts++
		if st.stopped.Load() {
			part.done() // not queued, so its callback is never called
		} else if err := st.stagingSystem.StageChunks(stagingReq); err != nil {
			refusals.add(err)
			st.logger.Debug("staging refused a part, uploading it directly", "part", partNumber, "error", err)
			part.done() // not queued, so its callback is never called
		} else {
			st.staged.Store(true)
		}

		// Upload chunk
		uploadResp, err := st.client.UploadPart(ctx, &s3.UploadPartInput{
			Bucket:     aws.String(st.Transporter.config.Bucket),
			Key:        aws.String(uploadCtx.Archive.Key),
			UploadId:   aws.String(uploadCtx.UploadID),
			PartNumber: aws.Int32(partNumber),
			Body:       &ChunkReader{data: chunkData},
		})
		part.done() // the part is consumed, whether S3 took it or not
		if err != nil {
			return nil, fmt.Errorf("failed to upload part %d: %w", partNumber, err)
		}

		// Track completed part
		completedParts = append(completedParts, types.CompletedPart{
			ETag:       uploadResp.ETag,
			PartNumber: aws.Int32(partNumber),
		})

		// Update progress
		uploadCtx.UploadedSize += int64(n)
		uploadCtx.ChunkCount++

		// Update network metrics
		st.updateNetworkMetrics(uploadCtx, int64(n))

		partNumber++

		// Check for cancellation
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
	}

	// #2031 review: an archive that ends short of its size is a failure,
	// not an object short of it.
	if size := uploadCtx.Archive.Size; size > 0 && uploadCtx.UploadedSize != size {
		return nil, fmt.Errorf("read %d bytes of the archive, but its size is %d", uploadCtx.UploadedSize, size)
	}
	return completedParts, nil
}

// stagingRefusals counts an upload's parts, and those the stager refused, by
// the kind of its refusal (#2481).
type stagingRefusals struct {
	parts  int
	byKind map[string]int
	first  error // the first refusal's error

	// nothingStaged says the transporter's stager had taken no part, of
	// any upload, when this one ended; stopped, that Stop had been called.
	nothingStaged, stopped bool
}

// add counts a part the stager refused with err: by its StagingError's Type,
// or as "error".
func (r *stagingRefusals) add(err error) {
	if r.first == nil {
		r.first = err
	}
	kind := "error"
	var se *staging.StagingError
	if errors.As(err, &se) && se.Type != "" {
		kind = se.Type
	}
	if r.byKind == nil {
		r.byKind = map[string]int{}
	}
	r.byKind[kind]++
}

// routine says a refusal of kind is one the transporter's use makes routine:
// the cap or the queue being full, which load fills, or, once Stop is
// called, the stager having stopped (#2510's round-2 review).
func (r *stagingRefusals) routine(kind string) bool {
	switch kind {
	case "buffer_full", "queue_full":
		return true
	case "shut_down", "stager_inactive":
		return r.stopped
	}
	return false
}

// log logs the refusals of the upload uploadID of key, if there were any,
// in one line, once the upload has ended with failed. It is at Info when
// each refusal was routine, and at Warn when one wasn't, or when the
// transporter had staged no part (#2510's review): a full cap or queue then
// isn't load, since a stager takes the first part it is given. That was
// "every part of the upload refused", which another upload holding the cap,
// as load does, made routine (#2510's round-2 review). The line keeps the
// first refusal's error, as first_error, and says whether the upload
// failed: a refused part of an upload that failed may not have been
// uploaded.
func (r *stagingRefusals) log(logger *slog.Logger, key, uploadID string, failed error) {
	if len(r.byKind) == 0 {
		return
	}
	kinds := make([]string, 0, len(r.byKind))
	refused := 0
	level := slog.LevelInfo
	if r.nothingStaged && !r.stopped {
		level = slog.LevelWarn
	}
	for kind, n := range r.byKind {
		kinds = append(kinds, kind)
		refused += n
		if !r.routine(kind) {
			level = slog.LevelWarn
		}
	}
	sort.Strings(kinds)
	attrs := []any{"key", key, "upload_id", uploadID, "parts", r.parts, "refused", refused}
	for _, kind := range kinds {
		attrs = append(attrs, kind, r.byKind[kind])
	}
	// #2510's round-2 review: "first_error", not "error", which a refusal
	// that isn't a StagingError is counted under, and which on a failed
	// upload's line read as the upload's own error.
	attrs = append(attrs, "first_error", r.first)
	msg := "staging refused parts of the upload, which were uploaded directly"
	if failed != nil {
		msg = "staging refused parts of an upload that failed"
	}
	logger.Log(context.Background(), level, msg, attrs...)
}

// stagedPart releases a part's staged chunk once both its staging and its
// upload have ended, whichever ends last (#2025). A staging worker stages
// the part after StageChunks returns, so a release when the upload ended
// could come before the chunk was staged, which the stager then held until
// its ten-minute expiry; and a release when it was staged would free it
// while its part uploads.
type stagedPart struct {
	mu      sync.Mutex
	pending int // of the staging and the upload, how many haven't ended
	release func()
}

// newStagedPart is a stagedPart that calls release once both have ended.
func newStagedPart(release func()) *stagedPart {
	return &stagedPart{pending: 2, release: release}
}

// done records that the staging or the upload has ended, and releases the
// staged chunk once both have. Each calls it once.
func (p *stagedPart) done() {
	p.mu.Lock()
	p.pending--
	last := p.pending == 0
	p.mu.Unlock()
	if last {
		p.release()
	}
}

// maxEmptyReads is how many reads in a row that return no bytes and no
// error fillPart allows before it gives up, as bufio does.
const maxEmptyReads = 100

// fillPart reads r into buf until buf is full or r ends with io.EOF, and
// reports how much it read and whether r ended (#2020). Any other error is
// returned, io.ErrUnexpectedEOF included: from a reader it is a truncated
// stream, as a cut-off HTTP body, gzip or tar stream returns, not the
// archive's end (#2031 review). io.ReadFull returned a reader's own
// io.ErrUnexpectedEOF as its own short fill, so the loop took a truncated
// archive for a complete one.
func fillPart(r io.Reader, buf []byte) (n int, ended bool, err error) {
	for empty := 0; n < len(buf); {
		m, err := r.Read(buf[n:])
		n += m
		switch {
		case err == io.EOF:
			return n, true, nil
		case err != nil:
			return n, false, err
		case m > 0:
			empty = 0
		default:
			if empty++; empty >= maxEmptyReads {
				return n, false, io.ErrNoProgress
			}
		}
	}
	return n, false, nil
}

// updateStagingPerformance updates the staging system with actual performance data.
func (st *StagingTransporter) updateStagingPerformance(uploadCtx *StagedUploadContext, result *UploadResult) {
	if st.stagingSystem == nil {
		return
	}

	// Create performance record
	record := &staging.ChunkPerformanceRecord{
		ChunkID:          fmt.Sprintf("%s-upload", uploadCtx.Archive.Key),
		Size:             uploadCtx.TotalSize,
		CompressionRatio: st.calculateCompressionRatio(uploadCtx.Archive),
		UploadTime:       result.Duration,
		ThroughputMBps:   result.Throughput,
		NetworkCondition: st.getCurrentNetworkCondition(),
		Success:          true,
		ErrorType:        "",
		Timestamp:        time.Now(),
	}

	// Update performance history
	st.stagingSystem.UpdatePerformance(record.ChunkID, record)
}

// calculateCompressionRatio calculates the compression ratio for an archive.
func (st *StagingTransporter) calculateCompressionRatio(archive Archive) float64 {
	if archive.OriginalSize == 0 {
		return 1.0 // No compression
	}

	return float64(archive.Size) / float64(archive.OriginalSize)
}

// getCurrentNetworkCondition gets current network condition for staging decisions.
func (st *StagingTransporter) getCurrentNetworkCondition() *staging.NetworkCondition {
	// In a real implementation, this would get actual network metrics
	// For now, return a default condition
	return &staging.NetworkCondition{
		Timestamp:       time.Now(),
		BandwidthMBps:   50.0,  // Assume 50 MB/s
		LatencyMs:       20.0,  // Assume 20ms latency
		PacketLoss:      0.001, // Assume 0.1% packet loss
		Jitter:          2.0,   // Assume 2ms jitter
		CongestionLevel: 0.1,   // Assume 10% congestion
		Reliability:     0.95,  // Assume 95% reliability
		PredictedTrend:  staging.TrendStable,
	}
}

// classifyContentType classifies content type for staging decisions.
func (st *StagingTransporter) classifyContentType(compressionType string) string {
	switch compressionType {
	case "zstd", "gzip", "bzip2":
		return "compressed"
	case "tar":
		return "binary"
	default:
		return "binary"
	}
}

// updateNetworkMetrics updates network performance metrics.
func (st *StagingTransporter) updateNetworkMetrics(uploadCtx *StagedUploadContext, bytesTransferred int64) {
	now := time.Now()
	duration := now.Sub(uploadCtx.NetworkMetrics.LastUpdate)

	if duration > 0 {
		throughput := float64(bytesTransferred) / duration.Seconds() / (1024 * 1024) // MB/s
		uploadCtx.NetworkMetrics.CurrentThroughput = throughput
		uploadCtx.NetworkMetrics.LastUpdate = now
	}
}

// calculateStagingEfficiency calculates the efficiency gain from staging.
func (st *StagingTransporter) calculateStagingEfficiency(uploadCtx *StagedUploadContext) float64 {
	if uploadCtx.NetworkMetrics.CurrentThroughput == 0 {
		return 0.0
	}

	// Simple efficiency calculation based on achieved vs expected throughput
	expectedThroughput := 50.0 // Baseline expectation
	return uploadCtx.NetworkMetrics.CurrentThroughput / expectedThroughput
}

// abortMultipartUpload aborts a multipart upload. #1437: on a context of its
// own, bounded by AbortTimeout, since the upload's may be the one an interrupt
// cancelled, and an abort sent on it never reaches S3.
func (st *StagingTransporter) abortMultipartUpload(ctx context.Context, key, uploadID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), AbortTimeout)
	defer cancel()
	_, err := st.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(st.Transporter.config.Bucket),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
	})
	return err
}

// GetStagingMetrics returns current staging performance metrics.
func (st *StagingTransporter) GetStagingMetrics() *staging.StagingMetrics {
	if st.stagingSystem == nil {
		return nil
	}

	return st.stagingSystem.GetMetrics()
}

// Stop gracefully shuts down the staging system.
func (st *StagingTransporter) Stop() error {
	st.stopped.Store(true)
	if st.stagingSystem != nil {
		return st.stagingSystem.Stop()
	}
	return nil
}

// StagedUploadContext tracks the state of a staged upload operation.
type StagedUploadContext struct {
	Archive        Archive
	UploadID       string
	StartTime      time.Time
	TotalSize      int64
	UploadedSize   int64
	ChunkCount     int
	Errors         []error
	NetworkMetrics *NetworkMetrics
}

// NetworkMetrics tracks network performance during upload.
type NetworkMetrics struct {
	StartTime         time.Time
	LastUpdate        time.Time
	CurrentThroughput float64
	AverageThroughput float64
	PeakThroughput    float64
}

// ChunkReader provides an io.Reader interface for chunk data.
type ChunkReader struct {
	data   []byte
	offset int
}

// Read implements io.Reader for chunk data.
func (cr *ChunkReader) Read(p []byte) (n int, err error) {
	if cr.offset >= len(cr.data) {
		return 0, io.EOF
	}

	n = copy(p, cr.data[cr.offset:])
	cr.offset += n
	return n, nil
}

// Seek implements io.Seeker for compatibility with AWS SDK.
func (cr *ChunkReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		cr.offset = int(offset)
	case io.SeekCurrent:
		cr.offset += int(offset)
	case io.SeekEnd:
		cr.offset = len(cr.data) + int(offset)
	}

	if cr.offset < 0 {
		cr.offset = 0
	}
	if cr.offset > len(cr.data) {
		cr.offset = len(cr.data)
	}

	return int64(cr.offset), nil
}
