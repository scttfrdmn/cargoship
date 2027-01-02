package pipeline

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/sourcefs"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// Job represents a unit of work flowing through the pipeline
type Job struct {
	ID          int               // Job identifier
	Chunk       chunking.Chunk    // Chunk to process
	Archive     io.ReadCloser     // Streamed archive (from archiver)
	ArchiveSize atomic.Int64      // Size of archive
	S3Key       string            // S3 destination key
	Metadata    map[string]string // Additional metadata
	Error       error             // Error if job failed
	StartTime   time.Time         // When job started
	EndTime     time.Time         // When job completed
	Skipped     bool              // #447: chunk was skipped on resume (already uploaded), not re-uploaded
	Framed      bool              // #522: chunk will be a framed .tar.zst (compressed + FrameSize>0); set by the archiver before streaming so the uploader can skip the redundant whole-object hash (frames cover it)
	// CompressionLevel is the zstd level the archiver compressed the chunk at
	// (#1447): the --compression-level override, or the content-aware choice.
	// 0 when the chunk is a plain tar.
	CompressionLevel int

	// Phase 3.3: Compressed-aware chunking with adaptive sizing
	TargetCompressedSize int64 // Target compressed size from CompressedAwareChunker (0 = no target)
	EstimatedCompressed  int64 // Estimated compressed size from CompressionEstimator

	// Issue #103: Enhanced error reporting with shard context
	ShardID       int     // Shard identifier (e.g., 0, 1, 2, ..., 7 for 8 shards)
	ShardPrefix   string  // Shard prefix (e.g., "shard-0", "shard-1", ...)
	AttemptNumber int     // Current retry attempt (1 = first attempt, 2+ = retries)
	ErrorHistory  []error // History of errors from retry attempts

	// Issue #34 Phase 1.1: BufferedPipe tracking for pool return
	pipeReader *BufferedPipeReader // Reader side of pipe (for pool cleanup)
	pipeWriter *BufferedPipeWriter // Writer side of pipe (for pool cleanup)
	pipePool   *BufferedPipePool   // Pool to return pipe to after upload
	// archiveDone is closed when the archiver goroutine writing this job's pipe
	// has exited (#914). Nil when no goroutine writes the archive.
	archiveDone chan struct{}

	// #271: SHA-256 of the compressed archive stream, computed as the uploader
	// reads job.Archive. Valid only after the upload has consumed the stream;
	// read via ArchiveChecksum(). Nil when checksum capture isn't wired.
	archiveHasher *hashingReadCloser

	// #901: counts bytes read from Archive, so a failed upload attempt that
	// consumed part of the one-shot stream is not retried. See retryableAfter.
	archiveCounter *countingReadCloser
	// paced records that the congestion pacer already wraps Archive, so a retry
	// doesn't stack another pacer on top.
	paced bool

	// #271: per-file content SHA-256 (hex) captured by the archiver, keyed by
	// FileEntry.Path. For split files the value is the hash of that part, keyed
	// by "path#partIndex". Populated only when FileChecksums is enabled; read
	// into FileEntry.Checksum by the uploader when the chunk is recorded.
	fileChecksums   map[string]string
	fileChecksumsMu sync.Mutex
	// #987: per-file MD5 (hex), the hash DVC compares, taken in the same pass as
	// the SHA-256 and keyed by path. Whole files only: a split part has none.
	// Guarded by fileChecksumsMu; read into FileEntry.ContentHash.
	fileContentHashes map[string]string
	// archived records, per file (keyed like fileChecksums), the size and
	// modification time actually archived when they differ from the scan's (#910).
	archived   map[string]archivedFile
	archivedMu sync.Mutex
	// archivedBytes is the file bytes the archiver wrote to the chunk, once
	// archivedBytesSet (#1820). Guarded by archivedMu; read by uncompressedSize.
	archivedBytes    int64
	archivedBytesSet bool
	// padded is whether the archiver wrote an archive padding member to the
	// chunk, which archivedBytes doesn't count (the #2716 review, round 3).
	// Guarded by archivedMu; read by chunkWriter.
	padded bool

	// #436: per-file data offset within the chunk's uncompressed tar stream,
	// captured by the archiver's framer, keyed like fileChecksums (path, or
	// "path#part" for split parts). Read into FileEntry.ArchiveOffset by the
	// uploader when the chunk is recorded. Populated for every chunk, framed or
	// plain .tar (#492).
	fileArchiveOffsets   map[string]int64
	fileArchiveOffsetsMu sync.Mutex

	// #436: the chunk's random-access zstd frame index, set by the archiver once
	// the stream is fully written and read into ChunkEntry.Frames by the uploader.
	// Nil when framing is disabled (single-frame chunk).
	frames   []manifest.FrameEntry
	framesMu sync.Mutex

	// #1497: what this job stored, or a resume found stored, in each storage
	// class, counted by the uploader stage that chose the class (addStored) and
	// read into Result.StoredByClass.
	storedByClass map[types.StorageClass]ClassTotal
	// resumedByClass is, of storedByClass, the chunk a resume found the
	// interrupted run had stored (addResumed), read into
	// Result.ResumedByClass (#2199). storedByClassMu guards it too.
	resumedByClass  map[types.StorageClass]ClassTotal
	storedByClassMu sync.Mutex
	// class is the storage class of the job's chunk object, chosen once
	// (chunkClass), so every attempt and the budget ledger see the same one.
	class     types.StorageClass
	classOnce sync.Once
	// smallByClass is, of storedByClass's objects, those whose sizes the job
	// knows, and of them those under 128 KB (#2198), read into
	// Result.SmallByClass. Guarded by storedByClassMu.
	smallByClass map[types.StorageClass]SmallTotal

	// #1766: the files the job's stage left out because they vanished, were
	// replaced, or changed while they were read (noteSkipped), and their
	// keys, keyed like fileChecksums. Guarded by archivedMu.
	skippedFiles []SkippedFile
	skippedKeys  map[string]bool
	// nothingStored is set when the archiver left every file of the chunk
	// out, so its archive ended with an error and nothing was stored
	// (markNothingStored).
	nothingStored atomic.Bool
}

// SetFileArchiveOffset records one archived file/part's data offset within the
// chunk's uncompressed tar stream (#436; thread-safe, mirroring SetFileChecksum).
func (j *Job) SetFileArchiveOffset(key string, offset int64) {
	j.fileArchiveOffsetsMu.Lock()
	defer j.fileArchiveOffsetsMu.Unlock()
	if j.fileArchiveOffsets == nil {
		j.fileArchiveOffsets = make(map[string]int64)
	}
	j.fileArchiveOffsets[key] = offset
}

// FileArchiveOffsets returns a copy of the captured per-file archive offsets, or
// nil if none were captured.
func (j *Job) FileArchiveOffsets() map[string]int64 {
	j.fileArchiveOffsetsMu.Lock()
	defer j.fileArchiveOffsetsMu.Unlock()
	if len(j.fileArchiveOffsets) == 0 {
		return nil
	}
	out := make(map[string]int64, len(j.fileArchiveOffsets))
	for k, v := range j.fileArchiveOffsets {
		out[k] = v
	}
	return out
}

// SetFrames records the chunk's frame index (#436; thread-safe).
func (j *Job) SetFrames(frames []manifest.FrameEntry) {
	j.framesMu.Lock()
	defer j.framesMu.Unlock()
	j.frames = frames
}

// Frames returns the chunk's frame index, or nil if framing was disabled.
func (j *Job) Frames() []manifest.FrameEntry {
	j.framesMu.Lock()
	defer j.framesMu.Unlock()
	return j.frames
}

// SetFileChecksum records the content hash for one archived file/part
// (thread-safe; the archiver writes tar sequentially but this guards against
// future concurrency). Keyed by path, or "path#part" for split-file parts.
func (j *Job) SetFileChecksum(key, hexDigest string) {
	j.fileChecksumsMu.Lock()
	defer j.fileChecksumsMu.Unlock()
	if j.fileChecksums == nil {
		j.fileChecksums = make(map[string]string)
	}
	j.fileChecksums[key] = hexDigest
}

// FileChecksums returns a copy of the captured per-file content hashes, or nil
// if none were captured (checksum capture disabled).
func (j *Job) FileChecksums() map[string]string {
	j.fileChecksumsMu.Lock()
	defer j.fileChecksumsMu.Unlock()
	if len(j.fileChecksums) == 0 {
		return nil
	}
	out := make(map[string]string, len(j.fileChecksums))
	for k, v := range j.fileChecksums {
		out[k] = v
	}
	return out
}

// SetFileContentHash records the MD5 of one archived whole file (#987;
// thread-safe), keyed by path like SetFileChecksum.
func (j *Job) SetFileContentHash(key, hexDigest string) {
	j.fileChecksumsMu.Lock()
	defer j.fileChecksumsMu.Unlock()
	if j.fileContentHashes == nil {
		j.fileContentHashes = make(map[string]string)
	}
	j.fileContentHashes[key] = hexDigest
}

// FileContentHashes returns a copy of the captured per-file MD5s, or nil if none
// were captured (checksum capture disabled).
func (j *Job) FileContentHashes() map[string]string {
	j.fileChecksumsMu.Lock()
	defer j.fileChecksumsMu.Unlock()
	if len(j.fileContentHashes) == 0 {
		return nil
	}
	out := make(map[string]string, len(j.fileContentHashes))
	for k, v := range j.fileContentHashes {
		out[k] = v
	}
	return out
}

// ArchiveChecksum returns the hex SHA-256 of the uploaded archive stream, or ""
// if no checksum was captured for this job. Call only after upload completes.
func (j *Job) ArchiveChecksum() string {
	if j.archiveHasher == nil {
		return ""
	}
	return j.archiveHasher.Sum()
}

// ArchiveCompressedSize returns the true compressed size of the uploaded archive
// (the exact bytes PUT to S3), or 0 if the hashing wrapper wasn't wired. Call
// only after upload completes. Unlike ArchiveSize, this is not an estimate.
func (j *Job) ArchiveCompressedSize() int64 {
	if j.archiveHasher == nil {
		return 0
	}
	return j.archiveHasher.BytesRead()
}

// Stage represents a pipeline stage
type Stage interface {
	// Name returns the stage name for logging/metrics
	Name() string

	// Process processes a job and sends it to the next stage
	Process(ctx context.Context, job *Job) error

	// Start starts the stage workers
	Start(ctx context.Context) error

	// Stop stops the stage and waits for completion
	Stop() error

	// Stats returns stage statistics
	Stats() StageStats
}

// StageStats contains statistics for a pipeline stage
type StageStats struct {
	Name           string                 // Stage name
	JobsProcessed  int64                  // Total jobs processed
	JobsFailed     int64                  // Total jobs failed
	BytesProcessed int64                  // Total bytes processed
	TotalTime      time.Duration          // Total processing time
	AverageTime    time.Duration          // Average time per job
	ActiveWorkers  int                    // Current active workers
	QueuedJobs     int                    // Jobs waiting in queue
	Metadata       map[string]interface{} // Additional stage-specific metadata (Phase 3.2: shard distribution, etc.)
}

// Pipeline orchestrates the entire streaming pipeline
type Pipeline struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.RWMutex

	// Configuration
	config *PipelineConfig
	// names is what other uploads' manifests name, read once for a resume
	// (#2381 review): its checks before it stores anything, and its sweep.
	names otherNames

	// Stages
	scanner        *ScannerStage
	archiver       *ArchiverStage
	uploader       *UploaderStage       // Simulated uploader (for testing)
	s3Uploader     *S3UploaderStage     // Real AWS S3 uploader (single-prefix)
	directUploader *DirectUploaderStage // Issue #166: Direct uploader (fast path for small files)

	// scanVisited, when set, is the scanner's visited hook
	// (ScannerStage.visited) for the run: a hook for tests to change the tree
	// after the scan has read a file and before it is archived (#1741).
	scanVisited func(path string)
	// archiveReadHook, when set, is the archiver's readHook for the run: a
	// hook for tests to change a file while it is read (#2200, #1766).
	archiveReadHook func(path string, r io.Reader) io.Reader
	// recheckReadHook, when set, wraps the reader a resume's re-read reads a
	// stored file's bytes through (recheckStored): a hook for tests to change
	// the file, or stop the run, once the re-read has opened it (#2369).
	recheckReadHook func(path string, r io.Reader) io.Reader
	// skipped is the files the run left out (#1766), for its final manifest
	// to drop: Result.SkippedFiles, set before the manifest is written.
	skipped []SkippedFile

	// Phase 3: Multi-prefix parallel upload stages
	router              *PrefixRouter               // Routes jobs to per-prefix channels
	multiPrefixUploader *S3MultiPrefixUploaderStage // Per-prefix worker pools

	// Observability (Issue #155)
	tracer interface{} // *tracing.PipelineTracer for distributed tracing (type: *github.com/scttfrdmn/cargoship/pkg/observability/tracing.PipelineTracer)

	// Channels for communication between stages
	chunkChan   chan *Job
	archiveChan chan *Job
	resultChan  chan *Job

	// Phase 3: Per-prefix channels for parallel uploads
	prefixChans map[string]chan *Job // Key: "shard-N", Value: channel

	// Progress tracking
	progress *ProgressTracker

	// Errors
	errors []error

	// Manifest tracking
	manifestBuilder interface{} // *manifest.Builder for tracking files/chunks (type: *github.com/scttfrdmn/cargoship/pkg/manifest.Builder)
	finalManifest   interface{} // *manifest.Manifest set after upload completes (type: *github.com/scttfrdmn/cargoship/pkg/manifest.Manifest)
	manifestMu      sync.Mutex  // Protects manifest updates
	// storedManifest is the final manifest object Run stored, as it sent it
	// (StoredManifest, #1853).
	storedManifest manifest.SentObject

	// Deduplication tracking (Issue #108)
	dedupIndex   interface{} // *manifest.FileDeduplicationIndex for cross-shard deduplication (type: *github.com/scttfrdmn/cargoship/pkg/manifest.FileDeduplicationIndex)
	dedupEnabled bool        // Whether deduplication is enabled

	// Local state tracking (Issue #119: Enhanced resume)
	uploadState   interface{} // *resume.UploadState for local state persistence (type: *github.com/scttfrdmn/cargoship/pkg/resume.UploadState)
	uploadStateMu sync.Mutex  // Protects uploadState updates
	// resumedCycle is the cycle (resume.UploadSettings.Cycle) the local
	// resume state of the upload a resume continues recorded as the run
	// started, before any of its saves (localUploadState): "" for an
	// upload's, with no state to read, or for a state of another source or
	// destination. The #3154 review, rounds 8 and 9: the advice of a final
	// manifest stored while a run with no cycle resumed keys on it, as the
	// state at its ID may since be one this run saved, which records the
	// run's cycle (ManifestStoredWhileResumingError.Cycle).
	resumedCycle string
	// accessRecords are the access times the scan tiered the source's files
	// by, with the file each was read of, by slash-separated relative path
	// and as RecordedAccess.String encodes them, for the local resume state
	// to record (#1825, #1835 review). Only a run that keeps a state records
	// them.
	//
	// #1851: a record goes once a partial manifest that records its file as
	// stored is saved. They grew with the source, and every state save wrote
	// them all. A resume that uploads such a file again, once a change to the
	// source breaks its stored chunk, tiers it in the class it was stored in
	// (storedTier, #1955 review round 2).
	accessRecords   map[string]string
	accessRecordsMu sync.Mutex
	// storedUnsaved are the accessRecords keys of the files stored since the
	// partial-manifest save that last took them, which the next save to
	// succeed drops (#1851). accessRecordsMu guards it.
	storedUnsaved []string
	// droppedRecords are the accessRecords keys the partial-manifest saves
	// dropped since the last local-state save, which drops them from the
	// state's records too, since it merges accessRecords over them (#1851,
	// #1729 review). Every local-state save takes them (#1955 review round 2,
	// L1). accessRecordsMu guards it.
	droppedRecords []string
	// saveUnsure is set once a partial-manifest save failed after its request
	// was sent. S3 may still store it, as one abandoned at the interrupt
	// (periodicSave), after a later save: an older snapshot, which records
	// fewer files. From then on no record is dropped (#1851).
	// accessRecordsMu guards it.
	saveUnsure bool
	// scanRoot is the source the run scans, which accessRecords' keys are
	// relative to (#1851).
	scanRoot string

	// firstStored closes when the first chunk (or direct file) is stored, so the
	// resume state is saved then, not first at the 30 s tick (#1244).
	firstStored     chan struct{}
	firstStoredOnce sync.Once

	// The resume-state savers run until haltSavers, which waits for a save in
	// flight, so none lands after the final manifest has deleted the partial
	// manifest and the local state (#1244).
	saversStop     chan struct{}
	saversStopOnce sync.Once
	saversWG       sync.WaitGroup
	// partialStored is set once the upload's partial manifest is in S3: a
	// save of this run's stored it, or a resume read the one an earlier run
	// stored (#2392 review). An interrupted run reports it
	// (Result.PartialManifestStored): create upload --resume continues from
	// it with no local state.
	partialStored atomic.Bool
	// saveBound is how long a resume-state save may run once the run is
	// cancelled; zero is interruptSaveTimeout. Tests shorten it (#1779 review
	// round 2).
	saveBound time.Duration

	// Cleanup tracking (Issue #158)
	resumeIdx      *resumeIndex // #904: stored state of a resumed upload (nil unless ResumeMode)
	resumeSource   string       // #1435: the source_path the resumed upload's partial manifest records
	uploadedKeys   []string     // All uploaded S3 keys for cleanup on failure
	uploadedKeysMu sync.Mutex   // Protects uploadedKeys list
	uploadIDTaken  bool         // #1436: the final manifest's key was taken by another upload; set and read on Run's goroutine
	// uploadLocks are the locks of this run's upload's runs under this state directory
	// (#3137, lockUpload): taken in NewPipeline, released by Close (#3155
	// review, round 3).
	uploadLocks []*resume.UploadLock
	// cleanedStored is set when a fresh run's cleanup confirmed every
	// delete of what it stored (cleanupPartialUpload, Result.Cleaned); set
	// and read on Run's goroutine.
	cleanedStored bool
	// resumeStateRemoved is set when a fresh run's cleanup removed its local
	// resume state (Result.ResumeStateRemoved); set and read on Run's
	// goroutine.
	resumeStateRemoved bool
	// #1440: stored chunks a resume uploaded again, left out of the final
	// manifest and deleted once it is stored. #1959: and those holding only
	// files the source no longer has, and the direct files' entries it left
	// out (replacedFiles), whose objects are deleted too. undeleted is what
	// of them couldn't be deleted (Result.Undeleted). #2049: replacedDeleted
	// is what of them was deleted (Result.ReplacedDeleted). Set and read on
	// Run's goroutine. #2310: replacedCopies is the keys of those of
	// replacedFiles whose files the source still has, recorded as copies of
	// another file (Builder.Replaced).
	replacedChunks  []manifest.ChunkEntry
	replacedFiles   []manifest.FileEntry
	replacedCopies  map[string]bool
	undeleted       map[types.StorageClass]ClassTotal
	replacedDeleted map[types.StorageClass]ClassTotal
	// replacedSmall is, of replacedDeleted's objects, those whose sizes the
	// run knows, and those under 128 KB (#2275, Result.ReplacedSmallByClass).
	replacedSmall map[types.StorageClass]SmallTotal
	// #2004: when Run started, by the local clock, and what the sweep of a
	// resumed upload removed (Result.Swept). The sweep leaves anything S3
	// dates from then on. Set and read on Run's goroutine.
	runStarted time.Time
	swept      SweepTotal
	legacyKept LegacyKept // #2312: Result.LegacyKept

	// #1497: the classes of the objects a resume skips, listed once.
	resumed resumedClasses
}

// PipelineConfig contains configuration for the pipeline
type PipelineConfig struct {
	// Worker counts for each stage
	ScannerWorkers  int
	ArchiverWorkers int
	UploaderWorkers int

	// Buffer sizes for channels
	ChunkBufferSize   int
	ArchiveBufferSize int
	ResultBufferSize  int

	// S3 configuration
	S3Bucket string
	S3Prefix string
	S3Region string

	// Real S3 uploader configuration (optional)
	UseRealS3            bool                 // If true, use real AWS S3 uploader instead of simulated
	S3Client             interface{}          // *s3.Client for real uploads (type: *github.com/aws/aws-sdk-go-v2/service/s3.Client)
	S3PartSize           int64                // S3 multipart part size (default: 64MB)
	S3StorageClass       string               // S3 storage class (STANDARD, INTELLIGENT_TIERING, etc.)
	TierSelector         *StorageTierSelector // Issue #32: Automatic storage tier selection (nil = disabled, uses S3StorageClass)
	TierChunkingStrategy string               // Issue #164: Tier chunking strategy ("youngest-file" = v1 default, "tier-aware" = v2 opt-in)
	// Deprecated: S3SSEKMSKeyId was never read (#946); set KMSKeyID. It is still
	// honoured as a fallback so existing callers don't silently lose encryption.
	S3SSEKMSKeyId string
	// TagChunks writes every data object (packed chunk or direct-mode object)
	// with the lifecycle tag cargoship-object=chunk that the lifecycle templates
	// select on (#1077). Opt-in (--tag-chunks / tag_chunks): a tagged PUT needs
	// s3:PutObjectTagging, so a default upload must not depend on it. Manifests
	// are never tagged either way.
	TagChunks bool

	// Encryption configuration (Issue #163)
	KMSKeyID        string      // KMS key ID or ARN for data chunk encryption
	EncryptManifest bool        // Enable KMS envelope encryption for manifest
	KMSClient       interface{} // *kms.Client for manifest encryption (type: *github.com/aws/aws-sdk-go-v2/service/kms.Client)
	// ReadKMSClient reads the other uploads' manifests a resume checks
	// (#2381 review), encrypted or not, whatever this upload's encryption.
	// nil reads with KMSClient.
	ReadKMSClient *kms.Client

	// Advanced transporter configuration (v0.6.2)
	// If set, uses advanced S3 transporters (staging, adaptive, optimized) instead of basic SDK transfer manager
	// Set via NewPipelineTransporter() factory. Run closes a transporter that
	// factory made as it returns, ending its background goroutines (#1991):
	// it is an io.Closer, and still uploads after Close. If Run is never
	// called, the caller must close it (#1742). Run leaves a transporter the
	// caller built some other way open, even an io.Closer.
	Transporter interface{} // s3transport.BasicTransporter for advanced uploads (type: github.com/scttfrdmn/cargoship/pkg/aws/s3.BasicTransporter)

	// Multi-prefix optimization (Phase 3)
	EnableMultiPrefix bool   // If true, use multi-prefix parallel uploads (default: true)
	WorkersPerPrefix  int    // Workers per S3 prefix (default: 2)
	UploadID          string // Unique identifier for this upload session (format: {timestamp}-{random})
	WriterID          string // Per-agent writer identity for fleet isolation (#520); recorded in the manifest for attribution. Empty = legacy single-writer. The writers/<id>/ key segment is folded into S3Prefix by the CLI (see WriterPrefix), not here.
	ShardCount        int    // Number of S3 prefix shards for parallel uploads (default: 8)

	// Phase 3.2: Archiver-level sharding (eliminates router bottleneck)
	EnableArchiverSharding bool // If true, archiver shards directly to per-prefix channels (no router)

	// #316: CompressionLevel is an explicit override of content-aware compression.
	// 0 (the default) keeps per-chunk automatic selection (#105/#30); any other
	// value pins every chunk to that level and skips content analysis entirely.
	CompressionLevel int

	// #316: ShardStrategy chooses how the archiver assigns chunks to S3 prefix
	// shards: "round-robin", "hash", "size", "type", or "directory".
	// Empty means "round-robin".
	//
	// This applies in every mode, not just EnableArchiverSharding: the archiver
	// bakes the chosen shard into each chunk's S3 key, and the router only
	// re-reads it from there. With EnableArchiverSharding it additionally picks
	// the output channel.
	ShardStrategy string

	// #424: real congestion control on the upload path. EnableOptimization turns
	// on the BBR-fed pacer in the multi-prefix uploader; CongestionControl selects
	// the algorithm ("bbr", "cubic", "auto"). Passed to the uploader stage, which
	// paces job.Archive and feeds an S3 503 SlowDown back as a loss signal.
	EnableOptimization bool
	CongestionControl  string

	// #436: FrameSize cuts each compressed chunk's zstd stream into
	// independently-decodable frames once this many uncompressed bytes
	// accumulate, at a file boundary or mid-file (#502), writing a random-access
	// frame index into the manifest (format 2.1). 0 disables framing (a single
	// frame per chunk = the pre-2.1 layout). Passed through to ArchiverConfig.
	FrameSize int64

	// Phase 3.3: Compressed-aware chunking with adaptive sizing and padding
	EnableCompressedAwareChunking bool    // Enable compression-aware chunking (default: true)
	EnableArchivePadding          bool    // Enable padding to reach target sizes (default: true)
	MaxPaddingRatio               float64 // Maximum padding ratio (default: 0.25 = 25%)
	ForceChunkSizeMB              int     // Override adaptive sizing (0 = adaptive, default: 0)

	// Chunking configuration
	ChunkingConfig *chunking.ChunkingConfig

	// Issue #30: Magika AI file-type detection (optional; nil = disabled). Passed
	// through to the scanner stage's ScannerConfig.MagikaConfig — without this
	// plumbing the scanner never receives it and Magika never runs.
	MagikaConfig *config.MagikaConfig

	// Manifest configuration
	EnableManifest bool   // Enable manifest generation (default: true for real S3)
	SourcePath     string // Original source path for manifest
	// SourceLink is the symbolic link the source was given as, when the caller
	// followed it to the directory in SourcePath (#1359, manifest.ResolveSourceRoot).
	// Recorded in the manifest as source_link; empty for a directory.
	SourceLink string
	// SourceRoot, when set, is the source root the run reads through (#2273):
	// opened by the caller at the path Run is given, which it must be, and
	// closed by the caller after Run. Run refuses one that isn't a directory
	// held open (sourcefs.Root.Held). A ghostship cycle opens its watch path
	// once, and its delta scan and the pipeline read the same directory
	// whatever happens to its path. NewPipeline probes whether the source
	// ignores case through it too (#2273 review). nil has the run open the
	// root itself.
	SourceRoot *sourcefs.Root

	// StateNotes is where the run's removal of its local resume state once
	// the upload completes says what it did beside the removal, by kind
	// (resume.Notes, #3170 review, round 7): Replaced, the note of a parent
	// snapshot it removed with the state as a sound replacement, and
	// Warnings, a snapshot it couldn't remove, and a state it couldn't
	// remove or mark completed. A ghostship cycle's are its notes, which
	// its heartbeat carries and the agent logs, each kind under its own
	// label (#3170 review, round 6). A nil field is stderr, an upload's.
	StateNotes resume.Notes

	// ProbeSourceCase, when set, answers in place of
	// manifest.ProbeSourceFoldsCase whether the source ignores case (#2297
	// review): a hook for tests, which force an answer the filesystem they
	// run on can't give. A run leaves it nil.
	ProbeSourceCase func(dir string) *bool

	// #271: FileChecksums captures a per-file content SHA-256 during archiving
	// so `verify --deep` can confirm end-to-end source->restore identity.
	// On by default; the upload command exposes --no-file-checksums to disable
	// it for max-throughput bulk uploads.
	FileChecksums bool

	// SourceFiles is how many files the source holds, when the run uploads
	// only some of them, as a sync uploads the changed files (#1766): the
	// share of files a run may leave out is of these, or of the files its
	// scan found when that is more. 0 for a run that scans the whole source.
	SourceFiles int64

	// Deduplication configuration (Issue #108)
	EnableDeduplication bool // Enable cross-shard file deduplication (default: false)

	// Incremental sync configuration (Issue #148)
	IncludeOnlyFiles []string // If set, only upload these files (for incremental sync)
	ExcludePatterns  []string // #710: skip matching paths; matched per path segment relative to the source, so a directory pattern excludes its whole subtree
	SyncType         string   // "full" or "incremental" (for manifest)
	PreviousUploadID string   // Previous upload ID (for manifest chaining)
	DeletedPaths     []string // Paths removed in this incremental version (Issue #555; recorded in the manifest for the chain-merge tombstone set)
	TrackDeletes     bool     // Whether the writer of this version records deletions (#1757, Manifest.TrackDeletes): a sync's or cycle's --track-deletes; false for an upload
	AllowEmptySource bool     // The sync's --allow-empty-source (#1450), saved so a resume that works its deletions out again guards them as the sync did (#1959 review round 2)
	MaxDeletePercent int      // The sync's --max-delete-percent (#1450; 0 = manifest.DefaultMaxDeletePercent), saved as AllowEmptySource is; it caps the share of files a run may leave out too (#1766, DefaultMaxSkipPercent)
	Replaces         string   // The upload a full version written in place of an incremental one replaced as HEAD (#1890 review round 3, Manifest.ReplacesManifestID); "" for any other upload
	DatasetID        string   // Dataset chain identity (Issue #521); empty → this upload starts a new dataset (its own root)
	VersionOrdinal   int      // 1-based position of this version in the dataset chain (Issue #521)
	SyncCycle        string   // The command whose cycle this is (resume.CycleSync, resume.CycleGhostship), recorded in its resume state; "" for an upload (#1625 review)
	AllowMixedRoots  *bool    // Whether `upload --incremental` was run with --allow-mixed-roots (#1827), recorded in its resume state so a resume applies it; nil for an upload that builds on no version, and for a sync or ghostship cycle, which takes no --allow-mixed-roots
	// NotBefore is the time a read by date counts the version a full
	// version replaced (Replaces) from (#3053, manifest.EffectiveTimes), which the
	// full version records (Manifest.NotBefore) when it is later than its
	// own: a read counts it from there only while that version is stored.
	// Zero for any other upload.
	NotBefore time.Time
	// ResumeReplanned is set on a resume whose change set (IncludeOnlyFiles,
	// DeletedPaths) was worked out again against the source as it is now
	// (#1959 review round 1). Its DeletedPaths then replace the ones the
	// partial manifest records, the interrupted run's (round 2): those were
	// kept, so a deletion undone since was still recorded, and one made since
	// wasn't.
	ResumeReplanned bool

	// Progress tracking
	EnableProgress   bool
	ProgressInterval time.Duration
	// Quiet drops the pipeline's informational lines (direct mode,
	// deduplication, skipped chunks, and since #1300 the "Manifest uploaded"
	// line), for a command's --quiet (#1254). Warnings and errors still print.
	Quiet bool

	// Timeouts
	StageTimeout time.Duration

	// Resume configuration (Issue #157: Resume capability)
	// ResumeMode enables resume capability. A resumed run skips a chunk, or a
	// direct-mode file, the interrupted run stored only once a listing of the
	// upload finds its object still in S3 at its recorded size (#904, #2201,
	// #2270), and, where the partial manifest records per-file checksums,
	// once a re-read of its files finds their bytes unchanged (#2369).
	ResumeMode     bool
	ResumeUploadID string // Upload ID to resume (empty = auto-detect)
	// TrustFlags are the trust flags the command that resumes was given,
	// each with a leading space and its value quoted for the shell, as
	// `cargoship resume` takes them: " --trust-plaintext-manifest",
	// " --trust-manifest-key K". The commands a resume's error names repeat
	// them (ManifestStoredWhileResumingError): a verify --deep without them
	// refuses the chain they trust, which reads as the files not restoring
	// (#3154). Empty for a command that takes none.
	TrustFlags string
	// transferModeKept is set by KeepTransferMode: the resume state or the
	// partial manifest said how the upload stores its files (#1359).
	transferModeKept bool
	// transferModeListed is set by KeepListedTransferMode: the caller listed
	// the upload's objects for its mode, so the pipeline doesn't (#1856).
	transferModeListed bool
	// directKept is set by KeepDirectUpload: the version an incremental
	// builds on stores each file as its own object, so this one does too.
	directKept bool

	// Partial manifest saving (Issue #157: Resume capability)
	EnablePartialManifest       bool          // Enable periodic manifest saves (default: true for real S3)
	PartialManifestSaveInterval time.Duration // How often to save partial manifest (default: 30s)

	// Local state persistence (Issue #119: Enhanced resume with local state)
	EnableLocalState       bool          // Enable local state file persistence (default: true)
	LocalStateSaveInterval time.Duration // How often to save local state (default: 30s)
	DisableFileHashing     bool          // Skip file hashing for change detection (faster but less safe)

	// Direct upload optimization (Issue #166: Small file optimization)
	EnableDirectUpload      bool    // Enable fast path for small files (bypasses archiving/compression)
	DirectUploadThresholdMB int     // Max total size for direct upload mode (default: 500MB)
	DirectUploadMaxFiles    int     // Max file count for direct upload (default: 50000)
	DirectUploadAvgSizeMB   float64 // Max average file size for direct upload (default: 5MB)
	DirectUploadWorkers     int     // Worker count for direct upload (default: 256, matches s5cmd)
	ForceDirectUpload       bool    // Force direct upload regardless of thresholds (for testing)
	EnableAutoDirectUpload  bool    // Auto-enable direct upload when thresholds met (default: true)

	// Cleanup configuration (Issue #158: Automatic cleanup on failure)
	CleanupOnFailure bool // Automatically delete partial uploads on error (default: true)

	// Observability configuration (Issue #155: Distributed tracing)
	EnableTracing bool        // Enable distributed tracing with OpenTelemetry (default: false)
	Tracer        interface{} // Optional: Pre-configured tracer (type: *github.com/scttfrdmn/cargoship/pkg/observability/tracing.PipelineTracer)

	// DVC budget integration (Issue #183)
	ProjectID string            // Project ID for cost tracking (e.g. "dvc_cache" for DVC remotes)
	Tags      map[string]string // Custom tags for cost records (e.g. {"dvc_cache": "true", "dvc_operation": "push"})

	// DVC pipeline metadata (Issue #185)
	DVCPipelineData *manifest.DVCPipeline // Pipeline provenance extracted from dvc.yaml + dvc.lock
	GitMetadataData *manifest.GitMetadata // Git repository state at upload time
}

// DefaultUploadPartSize is the multipart part size archive uploads use (64 MiB).
const DefaultUploadPartSize int64 = 64 << 20

// DefaultUploadConfig returns the PipelineConfig that every command writing an
// archive starts from: upload, sync, resume, create upload and migrate (#1038).
// It holds what an archive records and how it is stored; each command then sets
// its source, destination, workers and flag values on top.
//
// Before this each command built its own literal, and a field one of them left
// out took Go's zero value: create upload and migrate recorded no per-file
// checksums and no frame index, so `migrate --delete-original` could delete an
// original whose replacement couldn't be verified file by file, and sync
// recorded no frame index.
//
// The defaults are:
//   - real S3 (UseRealS3) with a manifest (EnableManifest)
//   - per-file SHA-256 checksums (FileChecksums) and DefaultFrameSize frames
//   - CompressionLevel 0, content-aware compression; a level pins every chunk (#316)
//   - multi-prefix sharding, 2 workers per prefix, DefaultUploadPartSize parts
//
// Partial manifests, cleanup on failure and worker counts stay with each
// command: sync runs as fleet agents that may not delete, and resume must keep
// what earlier runs stored.
func DefaultUploadConfig() *PipelineConfig {
	return &PipelineConfig{
		UseRealS3:         true,
		EnableManifest:    true,
		FileChecksums:     true,
		FrameSize:         DefaultFrameSize,
		EnableMultiPrefix: true,
		WorkersPerPrefix:  2,
		S3PartSize:        DefaultUploadPartSize,
	}
}

// Progress represents current pipeline progress
type Progress struct {
	// Totals. TotalFiles and TotalBytes are what the scan found: the workload
	// estimate until the walk ends, then its exact count (#1438).
	TotalFiles  int64
	TotalBytes  int64
	TotalChunks int

	// Completed. FilesProcessed and BytesProcessed count every chunk the
	// uploaders finished with, failed ones included, and BytesProcessed is in
	// archive bytes.
	FilesProcessed  int64
	BytesProcessed  int64
	ChunksCompleted int

	// StoredFiles and StoredBytes are the files, and their source bytes, of
	// the chunks stored without error, a chunk a resume skipped as already
	// stored included. The local resume state records them (#1438).
	StoredFiles int64
	StoredBytes int64

	// In progress
	ChunksInProgress int
	BytesInFlight    int64

	// Time tracking
	StartTime    time.Time
	ElapsedTime  time.Duration
	EstimatedETA time.Duration

	// Throughput
	FilesPerSecond float64
	BytesPerSecond float64

	// Stage breakdown
	ScanTime    time.Duration
	ArchiveTime time.Duration
	UploadTime  time.Duration

	// Errors
	ErrorCount int
	LastError  error
}

// ProgressTracker tracks pipeline progress
type ProgressTracker struct {
	mu       sync.RWMutex
	progress Progress
	callback func(Progress)
}

// Result represents the final result of a pipeline execution
type Result struct {
	// Started is when Run started, by the local clock: the run stores
	// nothing before it, so its cost record books its storage from then
	// (cost.ClassUsage.StoredFrom, #3011). Zero for a result no Run made.
	Started        time.Time
	Success        bool
	TotalFiles     int64
	TotalBytes     int64
	ChunksCreated  int
	ChunksUploaded int
	ChunksSkipped  int // Issue #157: Number of chunks skipped (already uploaded)
	TotalChunks    int // Issue #157: Total chunks (skipped + uploaded + created)
	TotalTime      time.Duration
	Errors         []error
	Progress       Progress
	FailedJobs     []*Job   // Issue #103: Track failed jobs for detailed error reporting
	UploadedKeys   []string // Issue #158: Track all uploaded S3 keys for cleanup on failure
	UploadID       string   // Issue #158: Upload ID for cleanup operations
	// ManifestStamp is the final manifest object this run stored, as S3
	// reported it (#1830); nil when it stored none. A write-only writer
	// records it in its manifest cache, to see in a listing later that the
	// manifest was replaced in place.
	ManifestStamp *manifest.ObjectStamp
	// Interrupted is set when the caller cancelled the run (SIGINT or SIGTERM in
	// the CLI). The stored chunks are kept, with the partial manifest and the
	// local state that record them, for --resume (#1244).
	Interrupted bool
	// PartialManifestStored is set, on an interrupted run, when the upload's
	// partial manifest is in S3 (#2392 review): this run saved it, at the
	// interrupt or before, or it resumed the one an earlier run saved. A
	// `create upload --resume` continues from it even where the local
	// resume state wasn't saved.
	PartialManifestStored bool
	// DirectUpload is set when the run stored each file as its own object
	// (direct mode) rather than packing files into chunks (#1294).
	DirectUpload bool
	// StoredData is set when the run stored a chunk or a direct file
	// (markFirstStored), so an interrupted run's command can say whether S3
	// holds anything of it (#2627). A run stopped before its first store
	// holds nothing there; its open multipart uploads are aborted.
	StoredData bool
	// Cleaned is set when the run's failure cleanup deleted every object
	// the run stored, its partial manifest with them, each delete
	// confirmed: a fresh run's, with CleanupOnFailure. S3 then holds
	// nothing of it, though StoredData is set, so the budget gate's
	// reservation for it can go (#2880 review). A resumed run's cleanup
	// keeps what its manifest records, so it is never set for one; nor for
	// a cleanup that found no key to delete (#2880 review, round 3).
	Cleaned bool
	// SentUnanswered is set when the run sent a PUT that S3 never answered
	// as stored (#2880 review, round 6): one that failed, or whose response
	// was lost, which S3 may have stored, or may store after the run's
	// cleanup. The run may then hold data in S3 though StoredData is unset,
	// and Cleaned is never set with it.
	SentUnanswered bool
	// ResumeStateRemoved is set when the run's failure cleanup removed the
	// upload's local resume state, as a fresh run's does (#1244), so no
	// `cargoship resume` can continue the upload (#2880 review, round 6). A
	// resumed run's cleanup keeps it.
	ResumeStateRemoved bool
	// StoredByClass is what the run stored in each storage class, counting what
	// a resume found already stored (#1497). With --auto-tier the chunks, or the
	// direct objects, land in different classes, and the budget ledger records
	// each class at its own rate. Empty when no S3 uploader stored anything.
	StoredByClass map[types.StorageClass]ClassTotal
	// ResumedByClass is, of StoredByClass, what a resume found its upload's
	// interrupted runs had stored, by class (#2199): the chunks it skipped,
	// counted as StoredByClass counts them, and what it left out of its
	// manifest and couldn't delete (Undeleted). S3 has billed them since
	// those runs, and the budget books them from the upload's first run's
	// start. The files a direct upload's resume skipped aren't counted here:
	// the resume state's CompletedBytes records them. Empty on a run that
	// resumes nothing.
	ResumedByClass map[types.StorageClass]ClassTotal
	// Undeleted is what a resume left out of its final manifest and couldn't
	// delete (#1959): stored chunks whose files it stored again, or which
	// hold only files the source no longer has, and the objects of direct
	// files the source no longer has. No manifest lists them and they stay
	// billed, so the budget ledger counts them: StoredObjects and
	// StoredByClass include them, and a resume's recorded bytes add Bytes.
	// #2004: and what the sweep of a resumed upload couldn't delete or abort.
	Undeleted ClassTotal
	// Swept is what the sweep of a resumed upload removed (#2004): the data
	// objects a stopped run stored under it that no manifest names, and the
	// multipart uploads it left open.
	Swept SweepTotal
	// LegacyKept is what the sweep of a resumed upload found and kept at keys
	// a direct upload before v0.44.0 stored its files at, which no manifest
	// names (#2312). The resume deletes none of them, and the budget doesn't
	// count them.
	LegacyKept LegacyKept
	// ReplacedDeleted is what a resume left out of its final manifest and
	// deleted (#2049), by the class each object was in, counted as
	// Undeleted counts what it couldn't, with what S3 stores of it (#2110
	// item 3). S3 bills an object deleted from a class with a minimum
	// storage duration for the rest of it, so the budget books that early
	// deletion, as it does the sweep's (ByClass).
	ReplacedDeleted map[types.StorageClass]ClassTotal
	// ReplacedSmallByClass is, of each class's ReplacedDeleted objects,
	// those whose sizes the run knows, and of them those under 128 KB
	// (#2275), as SmallByClass counts StoredByClass's. DeletedSmallIn gives
	// them, with the sweep's (SweepTotal.SmallByClass).
	ReplacedSmallByClass map[types.StorageClass]SmallTotal
	// SmallByClass is, of each class's StoredByClass objects, those whose
	// sizes the run knows, and of them those under 128 KB, which S3 bills at
	// the class's minimum (#2198). SmallObjectsIn gives them where it knows
	// each object's size.
	SmallByClass map[types.StorageClass]SmallTotal
	// SkippedFiles are the files the run left out because they vanished,
	// were replaced, or changed while they were read (#1766), by path. A run
	// that left some out, and no more than its cap allows, stores and
	// records every other file and writes its manifest, which doesn't list
	// them: Success stays set, and SkippedError is the command's error, which
	// exits 1. TotalFiles and TotalBytes don't count them.
	SkippedFiles []SkippedFile
}

// StoredObjects returns how many data objects the upload stored: one per file
// in direct mode, one per chunk otherwise, counting the chunks a resume found
// already stored, and those it couldn't delete (Undeleted, #1959). The budget
// recorder prices each one (#1294): S3 bills every object at least its
// class's minimum size, and each is a PUT.
func (r *Result) StoredObjects() int64 {
	if r.DirectUpload {
		return r.TotalFiles + r.Undeleted.Objects
	}
	return int64(r.TotalChunks) + r.Undeleted.Objects
}

// ScannerConfig configures the scanner stage
type ScannerConfig struct {
	RootPath        string
	Workers         int
	FollowSymlinks  bool
	ExcludePatterns []string

	// Issue #148: Incremental sync file filtering
	IncludeOnlyFiles []string // If set, only scan these files (relative paths)

	// Phase 3.3: Compressed-aware chunking
	UseCompressedAwareChunking bool // Enable compression-aware chunking
	ChunkTargetSizeMB          int  // Manual override (0 = adaptive)

	// Phase 5: Chunking configuration (optional, will use defaults if nil)
	ChunkingConfig *chunking.ChunkingConfig

	// Issue #30: Magika configuration for AI file type detection (optional)
	MagikaConfig *config.MagikaConfig

	// Issue #164: Tier-aware chunking configuration
	TierSelector         *StorageTierSelector // For tier-aware chunking (nil = tier-aware chunking disabled)
	TierChunkingStrategy string               // "youngest-file" (default) or "tier-aware"

	// mounts is the run's record of its SMB mounts, which each identity is
	// read on (#1732 review round 6); NewScannerStage makes one for a nil.
	mounts *smbMounts
}

// ArchiverConfig configures the archiver stage
type ArchiverConfig struct {
	Workers int

	// mounts is the run's record of its SMB mounts, which each file's
	// identity is checked on (#1732 review round 6); the constructor makes
	// one for a nil.
	mounts *smbMounts

	// SourcePath is the scan root. Source files are opened through an os.Root
	// anchored here so a path swapped to a symlink after scanning can't redirect
	// the read outside the tree (CSH-SEC-001).
	SourcePath string

	// CompressionLevel overrides content-aware per-chunk compression (#316).
	// 0 means automatic: analyze each chunk's predominant content type and pick
	// a level from it (#105/#30). Any other value pins every chunk to that
	// level and skips the analysis. Note that Go's zstd exposes only four
	// discrete levels, so many int values collapse onto the same behavior —
	// see EffectiveCompressionLevel.
	CompressionLevel int

	CompressionType string // "gzip", "zstd", "bzip2"
	BufferSize      int

	// Multi-prefix optimization (Phase 3)
	UploadID   string // Unique identifier for this upload session (format: {timestamp}-{random})
	ShardCount int    // Number of S3 prefix shards for parallel uploads (default: 8)

	// ShardStrategy selects the chunk→shard assignment function (#316).
	// One of "round-robin" (default), "hash", "size", "type", "directory".
	ShardStrategy string

	// Phase 3.3: Archive padding for uniform compressed chunk sizes
	EnablePadding        bool    // Enable zero-byte padding to reach target compressed sizes
	MaxPaddingRatio      float64 // Maximum allowed padding ratio (default: 0.25 = 25%)
	UseLowEntropyPadding bool    // Use low-entropy (zero-byte) padding (default: true for S3 optimization)

	// #271: FileChecksums enables per-file content hashing during archiving so
	// FileEntry.Checksum is populated for every file and `verify --deep` can
	// confirm end-to-end source->restore identity. On by default; disable for
	// max-throughput bulk uploads (adds a SHA-256 pass over each file's bytes).
	FileChecksums bool

	// #436: FrameSize cuts each compressed chunk into random-access zstd frames
	// once this many uncompressed bytes accumulate, at a file boundary or
	// mid-file (#502), so a file may span several frames (#3140). 0 = single
	// frame per chunk (pre-2.1 layout, no frame index). Read by the archiver's
	// framer.
	FrameSize int64
}

// UploaderConfig configures the uploader stage
type UploaderConfig struct {
	Workers     int
	PartSize    int64 // Size of each multipart upload part
	Concurrency int   // Concurrent parts per upload
	MaxRetries  int
	RetryDelay  time.Duration
}

// WorkerPool manages a pool of workers for a stage
type WorkerPool struct {
	workers   int
	semaphore chan struct{}
	wg        sync.WaitGroup
	ctx       context.Context
	cancel    context.CancelFunc
}

// NewWorkerPool creates a new worker pool
func NewWorkerPool(ctx context.Context, workers int) *WorkerPool {
	ctx, cancel := context.WithCancel(ctx)
	return &WorkerPool{
		workers:   workers,
		semaphore: make(chan struct{}, workers),
		ctx:       ctx,
		cancel:    cancel,
	}
}

// Submit submits work to the pool
func (p *WorkerPool) Submit(fn func(context.Context) error) error {
	select {
	case <-p.ctx.Done():
		return p.ctx.Err()
	case p.semaphore <- struct{}{}:
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			defer func() { <-p.semaphore }()
			_ = fn(p.ctx)
		}()
		return nil
	}
}

// Wait waits for all workers to complete
func (p *WorkerPool) Wait() {
	p.wg.Wait()
}

// Stop stops the worker pool
func (p *WorkerPool) Stop() {
	p.cancel()
	p.wg.Wait()
}

// AvailableWorkers returns the number of available workers
func (p *WorkerPool) AvailableWorkers() int {
	return len(p.semaphore)
}

// dataKMSKeyID is the KMS key every data object must be stored under with
// SSE-KMS, or "" for the bucket's default encryption (#946).
func (c *PipelineConfig) dataKMSKeyID() string {
	if c.KMSKeyID != "" {
		return c.KMSKeyID
	}
	return c.S3SSEKMSKeyId
}

// dataSSE is the server-side encryption mode for data objects: aws:kms when a
// key is configured, otherwise unset (the bucket default).
func (c *PipelineConfig) dataSSE() types.ServerSideEncryption {
	if c.dataKMSKeyID() != "" {
		return types.ServerSideEncryptionAwsKms
	}
	return ""
}

// releasePipe returns the job's pipe to its pool, but only once the archiver
// goroutine writing it has exited (#914). The reader can drain, or be closed,
// while that goroutine is still in its deferred tar/encoder/pipe Close.
// Returning the pipe then let the stale writer close or write into the next
// job's reused pipe: a panic, or an early clean EOF, which is a truncated chunk
// with a self-consistent checksum. The caller closes the reader first, which
// unblocks any write the goroutine is stuck in, so the wait is bounded.
func (j *Job) releasePipe() {
	if j.archiveDone != nil {
		<-j.archiveDone
	}
	if j.pipePool != nil && j.pipeReader != nil && j.pipeWriter != nil {
		j.pipePool.Put(j.pipeReader, j.pipeWriter)
		j.pipeReader, j.pipeWriter = nil, nil // a second release can't Put it again
	}
}
