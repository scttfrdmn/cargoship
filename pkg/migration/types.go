package migration

import (
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// MigrateRequest contains parameters for a migration operation
type MigrateRequest struct {
	// SourceArchive is the S3 URL of the traditional archive (e.g., s3://bucket/archive.tar.zst)
	SourceArchive string

	// Destination is the S3 URL prefix for the CargoHold upload (e.g., s3://bucket/dataset-sharded)
	Destination string

	// Region is the AWS region for S3 operations
	Region string

	// TempDir is the directory for temporary file extraction (default: OS temp)
	TempDir string

	// KeepTemp preserves extracted files after migration
	KeepTemp bool

	// DeleteOriginal deletes the source archive after successful migration
	DeleteOriginal bool

	// ShardCount is the number of shards for CargoHold (1-100, default: 8)
	ShardCount int

	// CompressionLevel pins every chunk to this zstd level (1-22). 0, the
	// default, keeps per-chunk content-aware selection, as upload does (#316, #1038).
	CompressionLevel int

	// StorageClass is the S3 storage class (default: STANDARD)
	StorageClass string

	// KMSKeyID, when set, stores the migrated data and manifest with SSE-KMS
	// under this key; "" uses the bucket's default encryption (#1459).
	KMSKeyID string

	// DryRun performs validation and estimation without executing migration
	DryRun bool

	// Quiet disables progress display
	Quiet bool

	// SkipValidation skips pre-flight validation checks
	SkipValidation bool
}

// MigrateResult contains the result of a migration operation
type MigrateResult struct {
	// Success indicates if the migration completed successfully
	Success bool

	// UploadID is the unique identifier for the CargoHold upload
	UploadID string

	// UploadStarted is when the re-upload started, by the local clock: it
	// stores nothing before then, so the budget recorder books its storage
	// from then (cost.ClassUsage.StoredFrom, #3011).
	UploadStarted time.Time

	// FilesExtracted is the number of files extracted from the archive
	FilesExtracted int64

	// FilesUploaded is the number of files uploaded to CargoHold
	FilesUploaded int64

	// BytesExtracted is the total bytes extracted (uncompressed)
	BytesExtracted int64

	// BytesUploaded is the bytes of the files uploaded, before compression
	// (pipeline.Result.TotalBytes), which the volume quota counts.
	BytesUploaded int64

	// StoredBytes is what S3 stores of the upload, its chunks' objects
	// (pipeline.Result.StoredBytes), which the budget prices its storage on
	// (#1702).
	StoredBytes int64

	// ShardsCreated is the number of shards the upload's chunks are in, which
	// is fewer than ShardCount when there are fewer chunks (#1798 review
	// round 1). It used to be ShardCount, whatever the upload made.
	ShardsCreated int

	// ShardIDs are the shards the upload's chunks are in, ascending.
	ShardIDs []int

	// ChunksCreated is the number of chunks created
	ChunksCreated int

	// ObjectsStored is the number of data objects the upload stored (#1294):
	// one per chunk, as migrate always packs into chunks (#1811). The budget
	// recorder prices each one.
	ObjectsStored int64

	// SmallObjects is, of ObjectsStored, the chunks under 128 KB, at what S3
	// stores of each (pipeline.Result.SmallObjects, #2275): the budget
	// recorder bills each at its class's minimum. nil when the upload
	// doesn't know each chunk's size, which it then bills on their average.
	SmallObjects *pricingfallback.SmallObjects

	// CompressionRatio is the achieved compression ratio
	CompressionRatio float64

	// Duration is the total migration time
	Duration time.Duration

	// ExtractionTime is the time spent extracting
	ExtractionTime time.Duration

	// UploadTime is the time spent uploading
	UploadTime time.Duration

	// ManifestLocation is the S3 URL of the generated manifest
	ManifestLocation string

	// TempDirectory is the temporary extraction directory used
	TempDirectory string

	// OriginalArchiveDeleted indicates if the original was deleted
	OriginalArchiveDeleted bool

	// OriginalDeleteRefused, when --delete-original was requested but the new
	// upload doesn't hold everything the archive did, says why the original was
	// kept (#911).
	OriginalDeleteRefused string

	// OriginalDeleteFailed, when --delete-original's DeleteObject of the
	// original failed, is that error (#2320 review). The new upload is
	// stored, and the original is still there, so the migration isn't a
	// Success: it said it was, and `migrate --delete-original` exited 0.
	OriginalDeleteFailed string

	// Errors contains any non-fatal errors encountered
	Errors []error
}

// DryRunEstimate contains cost and resource estimates for a migration
type DryRunEstimate struct {
	// SourceArchiveSize is the compressed archive size
	SourceArchiveSize int64

	// EstimatedUncompressedSize is the estimated uncompressed size
	EstimatedUncompressedSize int64

	// TempDiskSpaceRequired is the disk space needed for extraction
	TempDiskSpaceRequired int64

	// AvailableDiskSpace is the available disk space in temp directory
	AvailableDiskSpace int64

	// DiskSpaceUnknown is why AvailableDiskSpace isn't known, or "" when it
	// is (the #2800 review): the filesystem reports no size, where migrate
	// extracts with no byte limit, so that doesn't stop the migration, or the
	// free space can't be read, which does.
	DiskSpaceUnknown string

	// EstimatedShards is the number of shards that will be created
	EstimatedShards int

	// EstimatedChunks is the estimated number of chunks
	EstimatedChunks int

	// StorageClass is the class the costs are priced in: the request's, else
	// STANDARD (#1443).
	StorageClass string

	// EstimatedDownloadCost is the estimated AWS data transfer cost for
	// download: the archive's size at the internet egress price. Each cost is
	// net of the Pricer's contract pricing.
	EstimatedDownloadCost float64

	// EstimatedUploadCost is the estimated AWS request cost for upload: one
	// PUT per chunk at StorageClass's price per 1,000 (#1443).
	EstimatedUploadCost float64

	// EstimatedStorageCost is the monthly storage cost for the new format, at
	// StorageClass's price (#1443).
	EstimatedStorageCost float64

	// EstimatedDuration is the estimated migration time
	EstimatedDuration time.Duration

	// CanProceed indicates if migration can proceed (sufficient disk space, etc.)
	CanProceed bool

	// Warnings contains any warnings about the migration
	Warnings []string
}

// S3Location represents a parsed S3 URL
type S3Location struct {
	// Bucket is the S3 bucket name
	Bucket string

	// Key is the S3 object key
	Key string

	// Region is the AWS region (may be empty until resolved)
	Region string

	// IsValid indicates if the location was successfully parsed
	IsValid bool
}

// MigrationPhase represents the current phase of migration
type MigrationPhase string

const (
	PhaseValidation MigrationPhase = "validation"
	PhaseDryRun     MigrationPhase = "dry_run"
	PhaseExtraction MigrationPhase = "extraction"
	PhaseUpload     MigrationPhase = "upload"
	PhaseCleanup    MigrationPhase = "cleanup"
	PhaseComplete   MigrationPhase = "complete"
)

// ProgressUpdate represents progress during migration
type ProgressUpdate struct {
	// Phase is the current migration phase
	Phase MigrationPhase

	// Message is a human-readable status message
	Message string

	// BytesProcessed is the number of bytes processed in current phase
	BytesProcessed int64

	// TotalBytes is the total bytes for current phase (0 if unknown)
	TotalBytes int64

	// FilesProcessed is the number of files processed in current phase
	FilesProcessed int64

	// TotalFiles is the total files for current phase (0 if unknown)
	TotalFiles int64

	// ThroughputBytesPerSec is the current throughput
	ThroughputBytesPerSec float64

	// Elapsed is the time elapsed in current phase
	Elapsed time.Duration
}
