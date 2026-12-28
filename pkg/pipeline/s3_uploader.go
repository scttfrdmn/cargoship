// Package pipeline provides streaming pipeline for CargoShip v0.5.0
package pipeline

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	tmtypes "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	s3transport "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/observability/tracing"
	"go.opentelemetry.io/otel/trace"
)

// S3UploaderConfig configures the real S3 uploader stage
type S3UploaderConfig struct {
	Workers              int           // Number of concurrent upload workers (default: 8, matches shard count)
	PartSize             int64         // S3 multipart part size (default: 64MB)
	MaxRetries           int           // Maximum upload retry attempts
	RetryDelay           time.Duration // Delay between retries
	S3Client             *s3.Client    // AWS S3 client
	Bucket               string        // Target S3 bucket
	Prefix               string        // S3 key prefix (optional)
	StorageClass         types.StorageClass
	ServerSideEncryption types.ServerSideEncryption
	SSEKMSKeyId          string // Optional KMS key ID
	// TagChunks writes each chunk with the lifecycle tag (PipelineConfig.TagChunks, #1077).
	TagChunks bool

	// Issue #32: Automatic storage tier selection based on file access time
	TierSelector *StorageTierSelector // If nil, uses StorageClass for all uploads

	// Advanced transporter (v0.6.2)
	// If set, uses advanced S3 transporter instead of basic SDK transfer manager
	Transporter s3transport.BasicTransporter // Optional advanced transporter

	// #424: real congestion control. When EnableOptimization is set, the
	// multi-prefix uploader paces each archive stream through a BBR-fed pacer
	// (CongestionControl selects "bbr"/"cubic"/"auto") and feeds S3 503 SlowDown
	// back as a loss signal. Disabled → the pacer is a transparent passthrough.
	EnableOptimization bool
	CongestionControl  string
}

// S3UploaderStage uploads streaming archives to real AWS S3
type S3UploaderStage struct {
	config *S3UploaderConfig
	input  <-chan *Job
	output chan<- *Job
	pool   *WorkerPool
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.RWMutex
	stats  StageStats

	// Atomic counters
	jobsProcessed  atomic.Int64
	bytesProcessed atomic.Int64

	// S3 uploader
	uploader *transfermanager.Client

	// Manifest tracking (Issue #157)
	pipeline *Pipeline // Reference to parent pipeline for resume capability

	// Logging (Issue #155)
	logger *slog.Logger

	// sent is the prefix-relative key of every chunk this run sent a PUT for,
	// stored or not (#1643, as #1628 for the multi-prefix uploader). sentMu
	// guards it.
	sentMu sync.Mutex
	sent   []string
	// stored is the keys of sent that S3 answered as stored (#2880 review,
	// round 6), or that the run stored nothing of (noteNothing, round 7).
	// sentMu guards it.
	stored map[string]bool
	// answers is how S3 answered the writes of each key of sent (#2880
	// review, round 7). sentMu guards it.
	answers map[string]*writeAnswers
}

// noteSent records that a PUT is about to be sent for key.
func (s *S3UploaderStage) noteSent(key string) {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	s.sent = append(s.sent, key)
}

// SentKeys returns the prefix-relative key of every chunk this run sent a PUT
// for, stored or not. A chunk a resumed run skipped as already stored isn't
// listed. A failed upload's cleanup deletes them (#1643): S3 may hold a chunk
// the run counts as failed.
func (s *S3UploaderStage) SentKeys() []string {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	return append([]string(nil), s.sent...)
}

// noteStored records that S3 answered a PUT of key, which noteSent noted,
// as stored (#2880 review, round 6).
func (s *S3UploaderStage) noteStored(key string) {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	if s.stored == nil {
		s.stored = map[string]bool{}
	}
	s.stored[key] = true
}

// unconfirmed reports whether this run sent a PUT for a chunk that S3 never
// answered as stored (#2880 review, round 6): one that failed, or whose
// response was lost, which S3 may store after a failed run's cleanup listed
// and deleted the key (#1628). Not one of which S3 holds nothing the run
// sent (writeAnswers.storesNothing): S3 refused each attempt of each write
// of it, with an error answer (round 7), or none went out (round 8). And
// one answered as stored after an attempt of it whose answer was lost
// (writeAnswers.lostAny, round 8), which S3 may store after the listing
// and delete too.
func (s *S3UploaderStage) unconfirmed() bool {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	return slices.ContainsFunc(s.sent, func(k string) bool {
		a := s.answers[k]
		return !a.storesNothing() && (!s.stored[k] || a.lostAny())
	})
}

// noteNothing records that the run stored nothing of key, which noteSent
// noted: the archiver left every file of its chunk out (#1766), so its
// upload failed before S3 stored any of it (#2880 review, round 7).
func (s *S3UploaderStage) noteNothing(key string) {
	s.noteStored(key)
}

// answersOf is how S3 answered the writes of key, which noteSent noted, made
// at once (#2880 review, round 7).
func (s *S3UploaderStage) answersOf(key string) *writeAnswers {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	if s.answers == nil {
		s.answers = map[string]*writeAnswers{}
	}
	a := s.answers[key]
	if a == nil {
		a = &writeAnswers{}
		s.answers[key] = a
	}
	return a
}

// NewS3UploaderStage creates a new real S3 uploader stage
func NewS3UploaderStage(config *S3UploaderConfig, input <-chan *Job, output chan<- *Job, pipeline *Pipeline, logger *slog.Logger) (*S3UploaderStage, error) {
	if config == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}
	if config.S3Client == nil {
		return nil, fmt.Errorf("S3Client cannot be nil")
	}
	if config.Bucket == "" {
		return nil, fmt.Errorf("bucket cannot be empty")
	}
	if config.Workers <= 0 {
		config.Workers = 8 // Default to 8 workers to match shard count (Phase 4)
	}
	if config.PartSize <= 0 {
		config.PartSize = 64 * 1024 * 1024 // 64MB default
	}
	if config.MaxRetries <= 0 {
		config.MaxRetries = 3
	}
	if config.RetryDelay <= 0 {
		config.RetryDelay = time.Second
	}

	// Use default logger if none provided
	if logger == nil {
		logger = slog.Default()
	}

	// Create AWS S3 uploader with optimized settings (#384: transfermanager, which
	// aborts a failed multipart upload by default and manages its own buffers;
	// #1437: on a fresh context, so an interrupted upload's abort reaches S3).
	// #2880 review, round 7: its writes report how S3 answered each attempt
	// (answersOf).
	uploader := s3transport.NewTransferClient(answeringClient(config.S3Client), func(o *transfermanager.Options) {
		o.PartSizeBytes = config.PartSize
		o.Concurrency = 4 // Internal concurrency per upload
		// #522: skip the SDK's default per-upload CRC32 (redundant with our SHA-256).
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})

	return &S3UploaderStage{
		config:   config,
		input:    input,
		output:   output,
		uploader: uploader,
		pipeline: pipeline, // Issue #157: Reference for resume capability
		logger:   logger,   // Issue #155: Structured logging with trace context
		stats: StageStats{
			Name: "s3_uploader",
		},
	}, nil
}

// Name returns the stage name
func (s *S3UploaderStage) Name() string {
	return "s3_uploader"
}

// Start starts the S3 uploader stage
func (s *S3UploaderStage) Start(ctx context.Context) error {
	// Create child context from parent (inherits trace context for Issue #155)
	s.ctx, s.cancel = context.WithCancel(ctx)

	// Initialize worker pool with inherited context
	s.pool = NewWorkerPool(s.ctx, s.config.Workers)

	// Start worker goroutines
	for i := 0; i < s.config.Workers; i++ {
		s.wg.Add(1)
		go s.worker(s.ctx)
	}

	// Close output when all workers done
	go func() {
		s.wg.Wait()
		close(s.output)
	}()

	return nil
}

// Stop stops the S3 uploader stage
func (s *S3UploaderStage) Stop() error {
	if s.cancel != nil {
		s.cancel()
	}
	if s.pool != nil {
		s.pool.Stop()
	}
	s.wg.Wait()
	return nil
}

// shouldSkipUpload reports whether a resumed run may skip job because a stored
// chunk already holds exactly its files (#157, #904; see Pipeline.alreadyStored).
func (s *S3UploaderStage) shouldSkipUpload(ctx context.Context, job *Job) (bool, error) {
	if s.pipeline == nil {
		return false, nil
	}
	return s.pipeline.alreadyStored(ctx, job, s.config.S3Client, s.config.Bucket, s.config.Prefix)
}

// Process processes a single upload job (called by workers)
func (s *S3UploaderStage) Process(ctx context.Context, job *Job) error {
	startTime := time.Now()
	defer func() {
		if job.Archive != nil {
			_ = job.Archive.Close()
		}
	}()

	// Create job span if tracing enabled (Issue #155)
	var jobSpan trace.Span
	if s.pipeline != nil && s.pipeline.tracer != nil {
		tracer := s.pipeline.tracer.(*tracing.PipelineTracer)
		ctx, jobSpan = tracer.StartJobSpan(ctx, job.ID, job.ShardID)
		defer jobSpan.End()

		// Add file and S3 attributes
		tracer.AddFileAttributes(jobSpan, "", job.ArchiveSize.Load(), len(job.Chunk.Files))
		tracer.AddS3Attributes(jobSpan, s.config.Bucket, job.S3Key, "")
	}

	// Issue #157: Check if chunk should be skipped (resume mode)
	skip, err := s.shouldSkipUpload(ctx, job)
	if err != nil {
		if jobSpan != nil && s.pipeline != nil && s.pipeline.tracer != nil {
			tracer := s.pipeline.tracer.(*tracing.PipelineTracer)
			tracer.RecordError(jobSpan, err)
		}
		return fmt.Errorf("failed to check if upload should be skipped: %w", err)
	}

	if skip {
		// Chunk already uploaded - skip and mark as complete
		job.EndTime = time.Now()
		job.Skipped = true // #447: so waitForCompletion counts it as skipped, not uploaded
		// #1497: still stored, and billed, in the class the interrupted run chose.
		// What the interrupted run archived: see S3MultiPrefixUploaderStage (#1820).
		s.pipeline.addResumed(ctx, job, s.config)

		// Update statistics (but not bytes processed since we didn't actually upload)
		s.jobsProcessed.Add(1)

		// Log with trace context (Issue #155)
		tracing.InfoWithTrace(ctx, s.logger, "skipped chunk (already uploaded)",
			slog.Int("chunk_id", job.Chunk.ID),
			slog.String("s3_key", job.S3Key),
		)

		// Record success in span
		if jobSpan != nil && s.pipeline != nil && s.pipeline.tracer != nil {
			tracer := s.pipeline.tracer.(*tracing.PipelineTracer)
			tracer.RecordSuccess(jobSpan)
		}
		return nil
	}

	// #1643: before the first attempt, as the multi-prefix uploader notes its
	// chunks (#1628). S3 can store an attempt whose response, and every
	// retry's, is lost; the key was tracked only once a PUT succeeded, so a
	// failed run's cleanup left that chunk in S3, billed, with no manifest.
	s.noteSent(job.S3Key)
	answers := s.answersOf(job.S3Key) // #2880 review, round 7

	// Upload with retries
	var lastErr error
	attempts := 0
	for attempt := 0; attempt < s.config.MaxRetries; attempt++ {
		attempts++
		// Issue #103: Track attempt number for error reporting
		job.AttemptNumber = attempt + 1

		// Create retry span if this is a retry (Issue #155)
		var retrySpan trace.Span
		retryCtx := ctx
		if attempt > 0 && s.pipeline != nil && s.pipeline.tracer != nil {
			tracer := s.pipeline.tracer.(*tracing.PipelineTracer)
			retryCtx, retrySpan = tracer.StartRetrySpan(ctx, attempt+1)
			defer retrySpan.End()
		}

		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(s.config.RetryDelay):
			}
		}

		answers.call() // #2880 review, round 8: until this, nothing of it was sent
		if err := s.uploadToS3(withWriteAnswers(retryCtx, answers), job); err != nil {
			if job.storedNothing() { // #1766, as the multi-prefix uploader
				if attempt == 0 { // #2880 review, round 7, as the multi-prefix uploader
					s.noteNothing(job.S3Key)
				}
				job.EndTime = time.Now()
				return nil
			}
			lastErr = err
			// Issue #103: Track error history for detailed reporting
			if job.ErrorHistory == nil {
				job.ErrorHistory = make([]error, 0, s.config.MaxRetries)
			}
			job.ErrorHistory = append(job.ErrorHistory, fmt.Errorf("attempt %d: %w", attempt+1, err))

			// Record error in retry span
			if retrySpan != nil && s.pipeline != nil && s.pipeline.tracer != nil {
				tracer := s.pipeline.tracer.(*tracing.PipelineTracer)
				tracer.RecordError(retrySpan, err)
			}
			if ok, giveUp := retryableAfter(job, err); !ok { // #901
				lastErr = giveUp
				break
			}
			continue
		}

		// Success
		s.noteStored(job.S3Key)
		job.EndTime = time.Now()
		job.addSent(job.chunkClass(s.config)) // #1497, #1702
		s.jobsProcessed.Add(1)
		s.bytesProcessed.Add(job.ArchiveSize.Load())

		s.mu.Lock()
		s.stats.JobsProcessed++
		s.stats.BytesProcessed += job.ArchiveSize.Load()
		s.stats.TotalTime += time.Since(startTime)
		if s.stats.JobsProcessed > 0 {
			s.stats.AverageTime = s.stats.TotalTime / time.Duration(s.stats.JobsProcessed)
		}
		s.mu.Unlock()

		// Issue #158: Track uploaded key for cleanup on failure
		if s.pipeline != nil {
			s.pipeline.trackUploadedKey(job.S3Key)
		}

		// Issue #108: Update deduplication index with actual locations after successful upload
		if s.pipeline != nil && s.pipeline.dedupEnabled && s.pipeline.dedupIndex != nil {
			dedupIndex := s.pipeline.dedupIndex.(*manifest.FileDeduplicationIndex)
			for _, file := range job.keptFiles() { // #1766: not one left out
				// Check if file has content hash (stored by scanner during dedup filtering)
				if file.Metadata != nil {
					if hash, ok := file.Metadata["content_hash"]; ok {
						// Update location with actual shard/chunk/S3 key
						if err := dedupIndex.UpdateFileLocation(hash, job.ShardID, job.Chunk.ID, job.S3Key); err != nil {
							// Log warning but don't fail upload - dedup is best-effort
							tracing.WarnWithTrace(retryCtx, s.logger, "failed to update dedup location",
								slog.String("file", file.Path),
								slog.String("hash", hash),
								slog.String("error", err.Error()),
							)
						}
					}
				}
			}
		}

		// Record success in spans
		if s.pipeline != nil && s.pipeline.tracer != nil {
			tracer := s.pipeline.tracer.(*tracing.PipelineTracer)
			if jobSpan != nil {
				tracer.RecordSuccess(jobSpan)
			}
			if retrySpan != nil {
				tracer.RecordSuccess(retrySpan)
			}
		}

		return nil
	}

	// Record final error in job span
	if jobSpan != nil && s.pipeline != nil && s.pipeline.tracer != nil {
		tracer := s.pipeline.tracer.(*tracing.PipelineTracer)
		tracer.RecordError(jobSpan, lastErr)
	}

	return fmt.Errorf("upload failed after %d attempt(s): %w", attempts, lastErr)
}

// uploadToS3 performs the actual S3 upload using transporter or AWS SDK
func (s *S3UploaderStage) uploadToS3(ctx context.Context, job *Job) error {
	job.trackArchiveReads() // #901: see retryableAfter
	// Build S3 key with prefix
	s3Key := objectKeyFor(s.config.Prefix, job.S3Key)

	// Prepare metadata. #1822 review round 1: cargoship-chunk-size stays the
	// scan's sum. It is sent with the request that starts the upload, before
	// the archiver has written the chunk it streams, so the bytes archived
	// (job.uncompressedSize, which the manifest records) aren't known yet, and
	// S3 can't change an object's metadata after it is stored but by copying
	// it. Nothing reads it; the manifest is the record.
	metadata := map[string]string{
		"cargoship-chunk-id":    fmt.Sprintf("%d", job.ID),
		"cargoship-file-count":  fmt.Sprintf("%d", len(job.Chunk.Files)),
		"cargoship-chunk-size":  fmt.Sprintf("%d", job.Chunk.TotalSize),
		"cargoship-compression": "zstd",
		"cargoship-archive":     "tar",
	}

	// Choose upload path: transporter (advanced) or the SDK transfer manager (basic)
	if s.config.Transporter != nil {
		// Use advanced transporter (staging, adaptive, optimized)
		return s.uploadViaTransporter(ctx, s3Key, job, metadata)
	}

	// Fallback to basic SDK transfer manager (backward compatibility)
	return s.uploadViaManager(ctx, s3Key, job, metadata)
}

// uploadViaTransporter uploads using advanced S3 transporter
func (s *S3UploaderStage) uploadViaTransporter(ctx context.Context, s3Key string, job *Job, metadata map[string]string) error {
	// Storage class: pre-assigned tier (#164), TierSelector, or the default.
	storageClass := awsconfig.StorageClass(job.chunkClass(s.config))

	// Create transporter Archive struct
	// #2611: no Size. The chunk is streamed, so its length isn't known until
	// it is sent; job.ArchiveSize is the bytes the archiver read, before
	// compression, or 0 while it runs, never the object's length. The
	// transporter reports the bytes the body sent.
	archive := s3transport.Archive{
		Key:          s3Key,
		Reader:       job.Archive, // io.ReadCloser
		StorageClass: storageClass,
		Metadata:     metadata,
		Tagging:      aws.ToString(chunkTagging(s.config.TagChunks)), // #1077: opt-in lifecycle tag
	}

	// Upload via transporter.
	_, err := s.config.Transporter.Upload(ctx, archive)
	if err != nil {
		return fmt.Errorf("transporter upload failed for %s: %w", job.S3Key, err)
	}

	// #273: keep job.S3Key as the portable, prefix-relative key — do not
	// overwrite it with the SDK's full-URL Location (which bakes in
	// scheme/host/bucket and makes manifests non-portable / breaks cleanup).
	return nil
}

// uploadViaManager uploads using basic AWS SDK the SDK transfer manager (backward compatibility)
func (s *S3UploaderStage) uploadViaManager(ctx context.Context, s3Key string, job *Job, metadata map[string]string) error {
	// Storage class: pre-assigned tier (#164), TierSelector, or the default.
	storageClass := job.chunkClass(s.config)

	// Prepare upload input (#384: transfermanager's own input/enum types; string
	// casts preserve identical StorageClass/SSE values).
	input := &transfermanager.UploadObjectInput{
		Bucket:       aws.String(s.config.Bucket),
		Key:          aws.String(s3Key),
		Body:         job.Archive,
		StorageClass: tmtypes.StorageClass(string(storageClass)),
		Metadata:     metadata,
		Tagging:      chunkTagging(s.config.TagChunks), // #1077: opt-in lifecycle tag
	}

	// Add server-side encryption if configured
	if s.config.ServerSideEncryption != "" {
		input.ServerSideEncryption = tmtypes.ServerSideEncryption(string(s.config.ServerSideEncryption))
		if s.config.SSEKMSKeyId != "" {
			input.SSEKMSKeyID = aws.String(s.config.SSEKMSKeyId)
		}
	}

	// Ensure job.Archive implements io.Reader
	var reader io.Reader = job.Archive

	// Replace Body with reader to ensure interface satisfaction
	input.Body = reader

	// Upload (handles multipart automatically)
	_, err := s.uploader.UploadObject(ctx, input)
	if err != nil {
		return fmt.Errorf("S3 upload failed for %s: %w", job.S3Key, err)
	}

	// #273: keep job.S3Key as the portable, prefix-relative key — do not
	// overwrite it with the SDK's full-URL Location. See uploadViaTransporter.
	return nil
}

// worker processes jobs from input channel
func (s *S3UploaderStage) worker(ctx context.Context) {
	defer s.wg.Done()

	for {
		select {
		case <-ctx.Done():
			return
		case job, ok := <-s.input:
			if !ok {
				return
			}

			if err := s.Process(ctx, job); err != nil {
				job.Error = err
			}

			// Send to output channel
			select {
			case <-ctx.Done():
				return
			case s.output <- job:
			}
		}
	}
}

// Stats returns stage statistics
func (s *S3UploaderStage) Stats() StageStats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := s.stats
	stats.JobsProcessed = s.jobsProcessed.Load()
	stats.BytesProcessed = s.bytesProcessed.Load()
	stats.ActiveWorkers = s.config.Workers
	return stats
}

// GetUploadedBytes returns total bytes uploaded
func (s *S3UploaderStage) GetUploadedBytes() int64 {
	return s.bytesProcessed.Load()
}

// GetUploadedJobs returns total jobs uploaded
func (s *S3UploaderStage) GetUploadedJobs() int64 {
	return s.jobsProcessed.Load()
}
