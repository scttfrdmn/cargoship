// Package pipeline provides streaming pipeline for CargoShip v0.5.0
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	tmtypes "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager/types"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"
	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	s3transport "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/observability/tracing"
	"go.opentelemetry.io/otel/trace"
)

// S3MultiPrefixUploaderStage uploads to S3 using per-prefix worker pools for parallel uploads.
// This achieves 5-8x throughput improvement by leveraging S3's partition-level parallelism.
//
// Architecture:
//   - Map of per-prefix input channels (shard-0, shard-1, ..., shard-N)
//   - Dedicated worker pool for each prefix (WorkersPerPrefix workers)
//   - Each worker pool uploads to its assigned S3 prefix concurrently
//
// Phase 3.1: Multi-Prefix Parallel Upload
type S3MultiPrefixUploaderStage struct {
	config *S3UploaderConfig
	inputs map[string]<-chan *Job // Key: "shard-N", Value: input channel
	output chan<- *Job
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.RWMutex
	stats  StageStats

	// Per-prefix worker pools
	workersPerPrefix int

	// Atomic counters
	jobsProcessed  atomic.Int64
	bytesProcessed atomic.Int64

	// Per-prefix statistics
	perPrefixStats map[string]*prefixCounters

	// S3 uploader (shared across all workers)
	uploader *transfermanager.Client

	// v0.6.2: Advanced transporter (optional, shared across all shards)
	transporter s3transport.BasicTransporter

	// #424: real congestion control. Shared across all shard workers (one BBR
	// prober fed by every stream); nil-safe passthrough when optimization is off.
	// Note: per-shard pacers for independent BBR/CUBIC state is a future refinement.
	// #1868: Start builds it, and it stops when the workers finish.
	pacer *s3transport.CongestionPacer

	// Manifest tracking (Issue #97)
	pipeline *Pipeline // Reference to parent pipeline for manifest tracking

	// Logging (Issue #155)
	logger *slog.Logger

	// sent is the prefix-relative key of every chunk this run sent a PUT for,
	// stored or not (#1628). sentMu guards it.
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

// PrefixStats tracks statistics for a specific S3 prefix
type PrefixStats struct {
	jobsProcessed  int64
	bytesProcessed int64
	activeWorkers  int
}

// prefixCounters is a prefix's PrefixStats as its workers count them:
// atomic.Int64 is aligned for its 64-bit operations on every platform, as an
// int64 field isn't on a 32-bit one (#2534). GetPerPrefixStats copies them.
type prefixCounters struct {
	jobsProcessed  atomic.Int64
	bytesProcessed atomic.Int64
	activeWorkers  int
}

// NewS3MultiPrefixUploaderStage creates a new multi-prefix S3 uploader stage
func NewS3MultiPrefixUploaderStage(
	config *S3UploaderConfig,
	inputs map[string]<-chan *Job,
	output chan<- *Job,
	workersPerPrefix int,
	pipeline *Pipeline,
	logger *slog.Logger,
) (*S3MultiPrefixUploaderStage, error) {
	if config == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}
	if config.S3Client == nil {
		return nil, fmt.Errorf("S3Client cannot be nil")
	}
	if config.Bucket == "" {
		return nil, fmt.Errorf("bucket cannot be empty")
	}
	if len(inputs) == 0 {
		return nil, fmt.Errorf("no input channels provided")
	}
	if workersPerPrefix <= 0 {
		workersPerPrefix = 2 // Default: 2 workers per prefix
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

	// Initialize per-prefix stats
	perPrefixStats := make(map[string]*prefixCounters)
	for prefix := range inputs {
		perPrefixStats[prefix] = &prefixCounters{
			activeWorkers: workersPerPrefix,
		}
	}

	stage := &S3MultiPrefixUploaderStage{
		config:           config,
		inputs:           inputs,
		output:           output,
		workersPerPrefix: workersPerPrefix,
		uploader:         uploader,
		perPrefixStats:   perPrefixStats,
		logger:           logger, // Issue #155: Structured logging with trace context
		stats: StageStats{
			Name: "s3_multiprefix_uploader",
		},
		pipeline: pipeline, // Store reference for manifest tracking
	}

	// v0.6.2: Use transporter if configured (shared across all shards)
	if config.Transporter != nil {
		stage.transporter = config.Transporter
	}

	return stage, nil
}

// Name returns the stage name
func (s *S3MultiPrefixUploaderStage) Name() string {
	return "s3_multiprefix_uploader"
}

// Start starts the multi-prefix S3 uploader stage
func (s *S3MultiPrefixUploaderStage) Start(ctx context.Context) error {
	// Create child context from parent (inherits trace context for Issue #155)
	s.ctx, s.cancel = context.WithCancel(ctx)

	// #424: the congestion pacer. Disabled, it is a passthrough with no prober
	// goroutine. #1868: enabled, its prober loop runs until the workers finish,
	// or the run's context ends. It used to be started on context.Background()
	// when the stage was built, and only Stop stopped it, which the pipeline
	// never called, so every upload left a prober ticking at 10 Hz.
	s.pacer = s3transport.NewCongestionPacer(s.ctx, s.config.CongestionControl, s.config.EnableOptimization)

	// Start worker pools for each prefix
	for prefix, inputChan := range s.inputs {
		// Launch workers for this prefix
		for i := 0; i < s.workersPerPrefix; i++ {
			s.wg.Add(1)
			go s.prefixWorker(s.ctx, prefix, inputChan)
		}
	}

	// Close output when all workers done. The pacer first: the pipeline's
	// wait for the results ends when the output closes.
	go func() {
		s.wg.Wait()
		s.pacer.Close()
		close(s.output)
	}()

	return nil
}

// Stop stops the multi-prefix S3 uploader stage
func (s *S3MultiPrefixUploaderStage) Stop() error {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
	if s.pacer != nil {
		s.pacer.Close() // #424: stop the BBR prober goroutine
	}
	return nil
}

// noteSent records that this run sends a PUT for the chunk at key, a
// prefix-relative job key.
func (s *S3MultiPrefixUploaderStage) noteSent(key string) {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	s.sent = append(s.sent, key)
}

// SentKeys returns the prefix-relative key of every chunk this run sent a PUT
// for, stored or not. A chunk a resumed run skipped as already stored isn't
// listed. A failed upload's cleanup deletes them (#1628): S3 may hold a chunk
// the run counts as failed.
func (s *S3MultiPrefixUploaderStage) SentKeys() []string {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	return append([]string(nil), s.sent...)
}

// noteStored records that S3 answered a PUT of key, which noteSent noted,
// as stored (#2880 review, round 6).
func (s *S3MultiPrefixUploaderStage) noteStored(key string) {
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
func (s *S3MultiPrefixUploaderStage) unconfirmed() bool {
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
func (s *S3MultiPrefixUploaderStage) noteNothing(key string) {
	s.noteStored(key)
}

// answersOf is how S3 answered the writes of key, which noteSent noted, made
// at once (#2880 review, round 7).
func (s *S3MultiPrefixUploaderStage) answersOf(key string) *writeAnswers {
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

// prefixWorker processes jobs for a specific S3 prefix
func (s *S3MultiPrefixUploaderStage) prefixWorker(ctx context.Context, prefix string, input <-chan *Job) {
	defer s.wg.Done()

	for {
		select {
		case <-ctx.Done():
			return
		case job, ok := <-input:
			if !ok {
				// Input channel closed
				return
			}

			if err := s.processJob(ctx, job, prefix); err != nil {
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

// processJob processes a single upload job
// shouldSkipUpload reports whether a resumed run may skip job because a stored
// chunk already holds exactly its files (#157, #904; see Pipeline.alreadyStored).
func (s *S3MultiPrefixUploaderStage) shouldSkipUpload(ctx context.Context, job *Job) (bool, error) {
	if s.pipeline == nil {
		return false, nil
	}
	return s.pipeline.alreadyStored(ctx, job, s.config.S3Client, s.config.Bucket, s.config.Prefix)
}

func (s *S3MultiPrefixUploaderStage) processJob(ctx context.Context, job *Job, prefix string) error {
	startTime := time.Now()
	defer func() {
		if job.Archive != nil {
			_ = job.Archive.Close()
		}

		// Issue #34 Phase 1.1: Return BufferedPipe to pool after upload completes
		// This prevents memory leak by reusing pipes instead of creating new ones
		job.releasePipe()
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
		// The scan's size is what the interrupted run archived: the chunk is
		// skipped only when each file's scan matches the size its entry records
		// (storedChunkFor), and the entry records the size archived (#910), so a
		// file that changed in that run doesn't reach here (#1820).
		s.pipeline.addResumed(ctx, job, s.config)

		// Update statistics (but not bytes processed since we didn't actually upload)
		s.jobsProcessed.Add(1)

		s.pipeline.infof("⏭️  Skipped chunk %d (already uploaded)\n", job.Chunk.ID)

		// Record success in span
		if jobSpan != nil && s.pipeline != nil && s.pipeline.tracer != nil {
			tracer := s.pipeline.tracer.(*tracing.PipelineTracer)
			tracer.RecordSuccess(jobSpan)
		}
		return nil
	}

	// #1047: a chunk too big for any multipart upload fails here, once, before
	// any of it is read; retrying could not help.
	if _, err := chunkPartSize(s.config.PartSize, &job.Chunk); err != nil {
		return err
	}

	// #1628: before the first attempt, as the direct uploader notes its files
	// (#1338). S3 can store an attempt whose response, and every retry's, is
	// lost. The key used to be tracked only once a PUT succeeded, so a failed
	// run's cleanup left that chunk in S3, billed, with no manifest.
	s.noteSent(job.S3Key)
	answers := s.answersOf(job.S3Key) // #2880 review, round 7

	// Upload with retries
	var lastErr error
	attempts := 0
	for attempt := 0; attempt < s.config.MaxRetries; attempt++ {
		attempts++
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
			// #1766: the archiver left every file of the chunk out and ended
			// its archive, so nothing was stored, and a retry would read the
			// same end. The run counts the chunk as none (waitForCompletion).
			if job.storedNothing() {
				// #2880 review, round 7: so it is no PUT left unanswered
				// (unconfirmed). On a first attempt only: S3 may hold an
				// earlier attempt's.
				if attempt == 0 {
					s.noteNothing(job.S3Key)
				}
				job.EndTime = time.Now()
				return nil
			}
			lastErr = err

			// Record error in retry span
			if retrySpan != nil && s.pipeline != nil && s.pipeline.tracer != nil {
				tracer := s.pipeline.tracer.(*tracing.PipelineTracer)
				tracer.RecordError(retrySpan, err)
			}
			if ok, giveUp := retryableAfter(job, err); !ok {
				lastErr = giveUp
				break
			}
			continue
		}

		// Success - update statistics
		s.noteStored(job.S3Key)
		job.EndTime = time.Now()
		job.addSent(job.chunkClass(s.config)) // #1497, #1702
		s.jobsProcessed.Add(1)
		s.bytesProcessed.Add(job.ArchiveSize.Load())

		// Update per-prefix stats
		if prefixStats, exists := s.perPrefixStats[prefix]; exists {
			prefixStats.jobsProcessed.Add(1)
			prefixStats.bytesProcessed.Add(job.ArchiveSize.Load())
		}

		// Update global stats
		s.mu.Lock()
		s.stats.JobsProcessed++
		s.stats.BytesProcessed += job.ArchiveSize.Load()
		s.stats.TotalTime += time.Since(startTime)
		if s.stats.JobsProcessed > 0 {
			s.stats.AverageTime = s.stats.TotalTime / time.Duration(s.stats.JobsProcessed)
		}
		s.mu.Unlock()

		// Track chunk in manifest (Issue #97)
		if s.pipeline != nil && s.pipeline.manifestBuilder != nil {
			builder := s.pipeline.manifestBuilder.(*manifest.Builder)

			// Extract shard ID from S3 key (format: "prefix/uploads/uploadID/shard-N/chunk-M.tar.zst")
			shardID := extractShardIDFromS3Key(job.S3Key)

			// Extract file paths from chunk: #1766, but a file the archiver
			// left out, which the manifest doesn't list.
			kept := job.keptFiles()
			filePaths := make([]string, len(kept))
			for i, f := range kept {
				filePaths[i] = f.Path
			}

			s.pipeline.manifestMu.Lock()

			// Bind the chunk's files to it by path (#904), not by chunk ID.
			builder.BindChunkFiles(job.Chunk.ID, shardID, job.S3Key, job.boundFiles()) // #910: archived sizes

			// #271: record per-file content checksums captured during archiving
			// (no-op when file checksums are disabled).
			builder.SetFileChecksums(job.Chunk.ID, job.FileChecksums())
			builder.SetFileContentHashes(job.Chunk.ID, job.FileContentHashes()) // #987: MD5 for DVC

			// #436: record per-file uncompressed tar offsets captured during
			// archiving (no-op when framing is disabled).
			builder.SetFileArchiveOffsets(job.Chunk.ID, job.FileArchiveOffsets())

			// #436: the random-access frame index for this chunk, if framing was
			// active (nil for single-frame / plain-tar chunks).
			frames := job.Frames()
			// #522: for a framed chunk the whole-object hash was skipped (frames
			// cover it), so source both the true compressed size and the object
			// integrity from the frames: the per-frame CompressedSizes sum to the
			// exact object size, and the per-frame checksums are the integrity. An
			// unframed chunk uses the whole-object hasher's byte count + digest
			// (falling back to the uncompressed estimate only if it wasn't wired).
			var compressedSize int64
			var checksum string
			if len(frames) > 0 {
				builder.AddFormatFeature(manifest.FormatFeatureFrames)
				for _, f := range frames {
					compressedSize += f.CompressedSize
				}
			} else {
				compressedSize = job.ArchiveCompressedSize()
				if compressedSize == 0 {
					compressedSize = job.ArchiveSize.Load()
				}
				checksum = job.ArchiveChecksum()
			}

			// Add chunk entry (#271/#522: whole-object SHA-256 for unframed chunks;
			// empty for framed chunks, where FrameEntry.Checksum provides integrity).
			// #1820: the file bytes archived, as the file entries record (#910).
			uncompressed := job.uncompressedSize()
			builder.AddChunk(manifest.ChunkEntry{
				ID:               job.Chunk.ID,
				ShardID:          shardID,
				S3Key:            job.S3Key,
				FileCount:        len(kept),
				FilePaths:        filePaths,
				UncompressedSize: uncompressed,
				CompressedSize:   compressedSize,
				CreatedAt:        job.StartTime,
				UploadedAt:       job.EndTime,
				Checksum:         checksum,
				Frames:           frames,
				WrittenBy:        job.chunkWriter(), // #2716 review: "" once padded
			})
			builder.RecordChunkLevel(job.CompressionLevel) // #1447

			// Update shard stats
			builder.UpdateShardStats(
				shardID,
				job.S3Key,
				int64(len(kept)),
				uncompressed,
				compressedSize,
			)

			s.pipeline.manifestMu.Unlock()

			// Issue #158: Track uploaded key for cleanup on failure
			s.pipeline.trackUploadedKey(job.S3Key)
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
func (s *S3MultiPrefixUploaderStage) uploadToS3(ctx context.Context, job *Job) error {
	// Build S3 key with prefix
	s3Key := objectKeyFor(s.config.Prefix, job.S3Key)

	// #271: wrap the archive stream so we hash the exact bytes uploaded to S3.
	// Both upload paths (transporter, manager) read job.Archive, so wrapping
	// here covers both. The digest is finalized once the stream is consumed and
	// is read into ChunkEntry.Checksum after a successful upload.
	// #522: skip this whole-object hash for a framed chunk — its per-frame
	// checksums already tile the entire compressed object (a strict superset), so
	// the whole-object digest is redundant. Frames also carry the true compressed
	// size, so AddChunk sources that from them below. Unframed (e.g. plain-tar /
	// incompressible) chunks still get the whole-object hash.
	if job.Archive != nil && job.archiveHasher == nil && !job.Framed {
		job.archiveHasher = newHashingReadCloser(job.Archive)
		job.Archive = job.archiveHasher
	}
	// #901: count what attempts read, so a failed one that consumed the stream
	// is not retried (retryableAfter). Outermost, so it counts what S3 was sent.
	job.trackArchiveReads()

	// #424: pace the stream through the real congestion controller. After the
	// hashing wrap so the checksum still covers the exact uploaded bytes; a
	// passthrough when optimization is off. Both upload paths below read
	// job.Archive, so wrapping here covers transporter and manager alike.
	if s.pacer != nil && job.Archive != nil && !job.paced {
		job.Archive = s.pacer.WrapReadCloser(job.Archive)
		job.paced = true
	}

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

	// #1047: a chunk is streamed, so the multipart upload can't size its parts
	// from the object, and 10,000 parts of the configured size cap it (625 GiB
	// at 64 MiB). A larger chunk used to fail only once that much had been sent.
	// Scale the part size to the chunk up front, or refuse it before sending.
	partSize, err := chunkPartSize(s.config.PartSize, &job.Chunk)
	if err != nil {
		return err
	}

	// Choose upload path: transporter (advanced) or the SDK transfer manager
	// (basic). The transporter sends parts of its own configured size, so a
	// chunk that needs bigger parts goes through the manager.
	if s.transporter != nil && partSize <= s.transporterPartSize() {
		return s.uploadViaTransporter(ctx, s3Key, job, metadata)
	}
	return s.uploadViaManager(ctx, s3Key, job, metadata, partSize)
}

// S3 multipart limits (#1047).
const (
	maxUploadParts = 10_000  // parts per multipart upload
	maxPartSize    = 5 << 30 // bytes per part
)

// archiveSizeBound is an upper bound on the bytes the archiver writes for chunk:
// the files' bytes, a generous 4 KiB per file for its tar header, PAX records
// and block padding, 1 MiB for the end-of-archive blocks and the padding
// member's header, then a quarter more for archive padding (MaxPaddingRatio)
// and 1/64 more for zstd's worst-case expansion and frame headers.
func archiveSizeBound(chunk *chunking.Chunk) int64 {
	var raw int64
	for _, f := range chunk.Files {
		n := f.Length
		if n == 0 {
			n = f.Size
		}
		raw += n + 4<<10
	}
	raw += 1 << 20
	return raw + raw/4 + raw/64
}

// chunkPartSize returns the part size that uploads chunk in at most
// maxUploadParts parts (#1047): configured, or for a chunk too big for it the
// smallest whole number of MiB that fits. It fails, before anything is sent,
// when even maxPartSize parts can't hold the chunk.
func chunkPartSize(configured int64, chunk *chunking.Chunk) (int64, error) {
	bound := archiveSizeBound(chunk)
	const mib = 1 << 20
	need := (bound + maxUploadParts - 1) / maxUploadParts
	need = (need + mib - 1) / mib * mib
	if need <= configured {
		return configured, nil
	}
	if need > maxPartSize {
		return 0, fmt.Errorf("chunk %d holds %d files of %d bytes, which can compress to more than S3's multipart limit "+
			"of %d parts of 5 GiB; refusing it before upload (#1047)", chunk.ID, len(chunk.Files), chunk.TotalSize, maxUploadParts)
	}
	return need, nil
}

// transporterPartSize is the part size the configured transporter sends.
func (s *S3MultiPrefixUploaderStage) transporterPartSize() int64 {
	if n := s.transporter.GetConfig().MultipartChunkSize; n > 0 {
		return n
	}
	return 64 << 20 // NewPipelineTransporter's default
}

// uploadViaTransporter uploads using advanced S3 transporter
func (s *S3MultiPrefixUploaderStage) uploadViaTransporter(ctx context.Context, s3Key string, job *Job, metadata map[string]string) error {
	// #1000: the archive carries the chunk's storage class. It was left empty, so
	// the transporter fell back to its own config's class (unset by the CLI) and
	// every chunk on the default --transporter staging path was stored STANDARD.
	// #2611: no Size. The chunk is streamed, so its length isn't known until
	// it is sent; job.ArchiveSize is the bytes the archiver read, before
	// compression, or 0 while it runs, never the object's length. The
	// transporter reports the bytes the body sent.
	archive := s3transport.Archive{
		Key:          s3Key,
		Reader:       job.Archive,
		StorageClass: awsconfig.StorageClass(job.chunkClass(s.config)),
		Metadata:     metadata,
		Tagging:      aws.ToString(chunkTagging(s.config.TagChunks)), // #1077: opt-in lifecycle tag
	}

	// Upload via transporter.
	_, err := s.transporter.Upload(ctx, archive)
	if err != nil {
		s.maybeSignalThrottle(err, job)
		return fmt.Errorf("transporter upload failed for %s: %w", job.S3Key, err)
	}

	// #273: do NOT overwrite job.S3Key with result.Location. Location is a full
	// S3 URL (scheme/host/bucket baked in); job.S3Key is the portable,
	// prefix-relative key that goes into the manifest and the cleanup list.
	// Clobbering it made manifests non-portable and broke cleanup (which builds
	// sibling keys relative to the bucket). The object was written at
	// Prefix + "/" + job.S3Key, so the relative key is correct as-is.
	return nil
}

// chunkTagging is the x-amz-tagging value a data object is written with: the
// lifecycle chunk tag when the upload opted in (--tag-chunks, #1077), else nil,
// so a default upload sends no tag and never needs s3:PutObjectTagging.
func chunkTagging(tagChunks bool) *string {
	if !tagChunks {
		return nil
	}
	return aws.String(lifecycle.ChunkTagging)
}

// chunkStorageClass returns the storage class a chunk object is written with:
// the tier the tier-aware chunker pre-assigned (#164), else the TierSelector's
// pick for the chunk's most recently accessed file (#32), else the configured
// class (--storage-class). Every chunk upload path uses it, so a requested class
// can't be honoured on one path and dropped on another (#1000).
func chunkStorageClass(cfg *S3UploaderConfig, chunk *chunking.Chunk) types.StorageClass {
	return selectStorageClass(cfg.StorageClass, cfg.TierSelector, chunk.PreAssignedTier, chunk.Files)
}

// selectStorageClass is the one rule for the class a data object is stored in,
// for chunk objects (chunkStorageClass) and direct-mode objects alike (#1014):
// preAssigned when set, else the selector's pick for the most recently accessed
// of files, else configured.
//
// #1955 review round 2 (F1): a file a resume uploads again, which the upload
// already stored, counts in the class it was stored in (StoredTierKey,
// storedTier), not by its access time, and the object is in the warmest of
// those classes and the selector's pick for the other files. With every file
// stored, it is in the warmest stored class.
func selectStorageClass(configured types.StorageClass, selector *StorageTierSelector,
	preAssigned types.StorageClass, files []chunking.File) types.StorageClass {
	if preAssigned != "" {
		return preAssigned
	}
	if selector == nil || !selector.Enabled || len(files) == 0 {
		return configured
	}
	// Conservative: if ANY file in the chunk is hot, the whole chunk stays hot.
	var youngestAtime, youngestMtime time.Time
	var stored types.StorageClass // the warmest stored class
	unstored := false
	for _, file := range files {
		if class := types.StorageClass(file.Metadata[chunking.StoredTierKey]); tierWarmth(class) > 0 {
			if stored == "" || tierWarmth(class) < tierWarmth(stored) {
				stored = class
			}
			continue
		}
		unstored = true
		atimeStr, ok := file.Metadata["atime"]
		if !ok {
			continue
		}
		parsed, err := time.Parse(time.RFC3339, atimeStr)
		if err != nil {
			continue
		}
		if youngestAtime.IsZero() || parsed.After(youngestAtime) {
			youngestAtime = parsed
			youngestMtime = file.ModTime
		}
	}
	if !unstored {
		return stored
	}
	class := selector.SelectTier(youngestAtime, youngestMtime)
	if stored != "" && tierWarmth(class) > tierWarmth(stored) {
		return stored
	}
	return class
}

// tierWarmth ranks the classes --auto-tier picks from, warmest first:
// STANDARD 1, STANDARD_IA 2, GLACIER 3, DEEP_ARCHIVE 4. Another class is 0,
// and isn't compared.
func tierWarmth(class types.StorageClass) int {
	switch class {
	case types.StorageClassStandard:
		return 1
	case types.StorageClassStandardIa:
		return 2
	case types.StorageClassGlacier:
		return 3
	case types.StorageClassDeepArchive:
		return 4
	}
	return 0
}

// maybeSignalThrottle feeds an S3 server-side throttle (503 SlowDown /
// RequestLimitExceeded / ServiceUnavailable) to the congestion pacer as its loss
// signal (#424), so the estimated rate contracts and subsequent sends back off.
// Other errors are ignored — they aren't congestion.
func (s *S3MultiPrefixUploaderStage) maybeSignalThrottle(err error, job *Job) {
	if s.pacer == nil || err == nil {
		return
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return
	}
	switch apiErr.ErrorCode() {
	case "SlowDown", "RequestLimitExceeded", "ServiceUnavailable", "Throttling", "ThrottlingException":
		s.pacer.SignalThrottle(job.ArchiveSize.Load())
	}
}

// uploadViaManager uploads using basic AWS SDK the SDK transfer manager (backward
// compatibility), in parts of partSize (chunkPartSize, #1047).
func (s *S3MultiPrefixUploaderStage) uploadViaManager(ctx context.Context, s3Key string, job *Job, metadata map[string]string, partSize int64) error {
	// Prepare upload input (#384: transfermanager types; string casts preserve
	// identical StorageClass/SSE values).
	input := &transfermanager.UploadObjectInput{
		Bucket:       aws.String(s.config.Bucket),
		Key:          aws.String(s3Key),
		Body:         job.Archive,
		StorageClass: tmtypes.StorageClass(string(job.chunkClass(s.config))),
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

	// Upload (handles multipart automatically). A larger part size costs memory:
	// the manager buffers Concurrency+1 parts, so it is raised only for a chunk
	// that needs it.
	var opts []func(*transfermanager.Options)
	if partSize > s.config.PartSize {
		opts = append(opts, func(o *transfermanager.Options) { o.PartSizeBytes = partSize })
	}
	_, err := s.uploader.UploadObject(ctx, input, opts...)
	if err != nil {
		s.maybeSignalThrottle(err, job)
		return fmt.Errorf("S3 upload failed for %s: %w", job.S3Key, err)
	}

	// #273: keep job.S3Key as the portable, prefix-relative key — do not
	// overwrite it with the SDK's full-URL Location. See uploadViaTransporter.
	return nil
}

// Stats returns stage statistics
func (s *S3MultiPrefixUploaderStage) Stats() StageStats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := s.stats
	stats.JobsProcessed = s.jobsProcessed.Load()
	stats.BytesProcessed = s.bytesProcessed.Load()
	stats.ActiveWorkers = len(s.inputs) * s.workersPerPrefix
	return stats
}

// GetPerPrefixStats returns statistics for each S3 prefix
func (s *S3MultiPrefixUploaderStage) GetPerPrefixStats() map[string]PrefixStats {
	result := make(map[string]PrefixStats)
	for prefix, stats := range s.perPrefixStats {
		result[prefix] = PrefixStats{
			jobsProcessed:  stats.jobsProcessed.Load(),
			bytesProcessed: stats.bytesProcessed.Load(),
			activeWorkers:  stats.activeWorkers,
		}
	}
	return result
}

// GetUploadedBytes returns total bytes uploaded
func (s *S3MultiPrefixUploaderStage) GetUploadedBytes() int64 {
	return s.bytesProcessed.Load()
}

// GetUploadedJobs returns total jobs uploaded
func (s *S3MultiPrefixUploaderStage) GetUploadedJobs() int64 {
	return s.jobsProcessed.Load()
}

// extractShardIDFromS3Key extracts shard ID from S3 key
// Key format: "prefix/uploads/uploadID/shard-N/chunk-M.tar.zst"
func extractShardIDFromS3Key(s3Key string) int {
	parts := strings.Split(s3Key, "/")
	for _, part := range parts {
		if strings.HasPrefix(part, "shard-") {
			if id, err := strconv.Atoi(strings.TrimPrefix(part, "shard-")); err == nil {
				return id
			}
		}
	}
	return 0 // Default to shard 0 if not found
}
