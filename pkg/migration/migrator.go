package migration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/extraction"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// Migrator handles converting traditional archives to CargoHold format
type Migrator struct {
	s3Client *s3.Client
	config   *MigratorConfig

	// freeSpace is the free space of the filesystem a path is on:
	// getAvailableDiskSpace, which a test replaces.
	freeSpace func(path string) (int64, error)

	// inodeStat is the inodes the filesystem a path is on reports, in all
	// and free (statfs's f_files and f_ffree), and what its type says of
	// them: getInodeStat, which a test replaces (#2743). entryLimits judges
	// them.
	inodeStat func(path string) (files, ffree uint64, kind inodeKind, err error)

	// blockSize is the allocation unit of the filesystem a path is on, where
	// migrate trusts the filesystem's report of it, and 0 where it doesn't:
	// getBlockSize, which a test replaces (#2761). extractBlockOf counts an
	// extraction's files in it.
	blockSize func(path string) (int64, error)
}

// MigratorConfig contains configuration for the migrator
type MigratorConfig struct {
	// S3Client is the AWS S3 client for operations
	S3Client *s3.Client

	// ProgressCallback is called with progress updates (optional)
	ProgressCallback func(ProgressUpdate)

	// BeforeUpload, if set, is called once the archive is extracted, with the
	// bytes of the regular files it holds, before anything is written to the
	// destination. An error refuses the migration: nothing is uploaded, and
	// Migrate returns the error wrapped. The CLI's budget gate uses it (#1249).
	// objects is the data objects the upload will store, 0 when not known
	// (#1294). Migrate always packs into chunks (#1811), whose number isn't
	// known before the upload, so it is 0. members are the files the chunks
	// archive, for the gate's allowance for the archive's own overhead
	// (#1970), at the frame size the upload cuts.
	BeforeUpload func(ctx context.Context, extractedBytes, objects int64, members pipeline.ArchiveMembers) error

	// UploadStarting, if set, is called with the upload's ID once its
	// pipeline is made, just before it runs, and UploadRan with the run's
	// result (nil when it returned none) as soon as it returns, before
	// Migrate goes on. The CLI's budget gate names its reservation for the
	// upload with the first, and learns from the second whether S3 holds
	// anything the upload stored (#2880 review).
	UploadStarting func(uploadID string)
	UploadRan      func(result *pipeline.Result)

	// Pricer prices EstimateMigration's costs (#1443). nil is the fallback
	// table at list prices. The CLI's is a costs.Calculator: live from the
	// Price List where it can be, else the table, saying so, and net of the
	// contract pricing. The estimate had a price table of its own.
	Pricer Pricer
}

// Pricer prices a migration: storage in USD per GB-month and PUT-tier
// requests in USD per 1,000, by class, and internet egress in USD per GB, each
// at list and net of the contract pricing. costs.Calculator is one.
type Pricer interface {
	StorageRate(ctx context.Context, class awsconfig.StorageClass) pricing.Rate
	PutRequestRate(ctx context.Context, class awsconfig.StorageClass) pricing.Rate
	EgressRate(ctx context.Context) pricing.Rate
}

// tablePricer is the Pricer of a Migrator with none: the fallback table, at
// list prices.
type tablePricer struct{}

func (tablePricer) StorageRate(_ context.Context, class awsconfig.StorageClass) pricing.Rate {
	return listRate(pricingfallback.StoragePrice(class))
}

func (tablePricer) PutRequestRate(_ context.Context, class awsconfig.StorageClass) pricing.Rate {
	return listRate(pricingfallback.PutRequestPrice(class))
}

func (tablePricer) EgressRate(context.Context) pricing.Rate {
	return listRate(pricingfallback.InternetEgressUSDPerGB)
}

// listRate is the rate of price with no contract.
func listRate(price float64) pricing.Rate { return pricing.Rate{List: price, Net: price} }

// pricer is m's Pricer.
func (m *Migrator) pricer() Pricer {
	if m.config != nil && m.config.Pricer != nil {
		return m.config.Pricer
	}
	return tablePricer{}
}

// NewMigrator creates a new migrator instance
func NewMigrator(config *MigratorConfig) *Migrator {
	return &Migrator{
		s3Client:  config.S3Client,
		config:    config,
		freeSpace: getAvailableDiskSpace,
		inodeStat: getInodeStat,
		blockSize: getBlockSize,
	}
}

// Migrate performs a complete migration from traditional archive to CargoHold format
func (m *Migrator) Migrate(ctx context.Context, req *MigrateRequest) (*MigrateResult, error) {
	startTime := time.Now()

	result := &MigrateResult{
		Success: false,
	}

	// Phase 1: Validation
	m.sendProgress(ProgressUpdate{
		Phase:   PhaseValidation,
		Message: "Validating migration parameters",
	})

	if err := m.validate(ctx, req); err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}

	// Parse S3 locations
	source, err := ParseS3URL(req.SourceArchive)
	if err != nil {
		return nil, fmt.Errorf("invalid source archive URL: %w", err)
	}

	dest, err := ParseS3URL(req.Destination)
	if err != nil {
		return nil, fmt.Errorf("invalid destination URL: %w", err)
	}

	// Phase 2: Dry Run (if requested)
	if req.DryRun {
		estimate, err := m.EstimateMigration(ctx, req, source)
		if err != nil {
			return nil, fmt.Errorf("dry run estimation failed: %w", err)
		}
		return m.buildDryRunResult(estimate), nil
	}

	// Phase 3: Download & Extract
	m.sendProgress(ProgressUpdate{
		Phase:   PhaseExtraction,
		Message: "Downloading and extracting archive",
	})

	extractStart := time.Now()
	tempDir, extractStats, err := m.extractArchive(ctx, req, source)
	if err != nil {
		return nil, fmt.Errorf("extraction failed: %w", err)
	}
	extractDuration := time.Since(extractStart)

	result.TempDirectory = tempDir
	result.FilesExtracted = extractStats.FilesExtracted
	result.BytesExtracted = extractStats.BytesExtracted

	// Ensure cleanup of temp directory. #2314 review: a failure from here
	// on, an interruption included, names the directory KeepTemp kept
	// (extractedFiles.kept).
	files := &extractedFiles{dir: tempDir, keep: req.KeepTemp}
	defer files.remove(result)
	kept := files.kept

	// #1249: the caller's pre-write check (the budget gate), now that the
	// size to store is known and before any of it is written.
	if m.config != nil && m.config.BeforeUpload != nil {
		// #1811: no object count. #1294 counted a direct upload's, one a
		// file, and migrate no longer uploads direct.
		members := extractedMembers(tempDir, extractStats.FilesExtracted, m.pipelineConfig(req, dest, tempDir).FrameSize)
		if err := m.config.BeforeUpload(ctx, extractStats.BytesExtracted, 0, members); err != nil {
			return nil, kept(fmt.Errorf("refused before upload: %w", err))
		}
	}

	// Phase 4: Re-upload via Pipeline
	m.sendProgress(ProgressUpdate{
		Phase:   PhaseUpload,
		Message: "Uploading to CargoHold format",
	})

	uploadStart := time.Now()
	uploadResult, err := m.uploadCargoHold(ctx, req, dest, tempDir)
	if err != nil {
		return nil, kept(fmt.Errorf("upload failed: %w", err))
	}
	uploadDuration := time.Since(uploadStart)

	result.UploadID = uploadResult.UploadID
	result.UploadStarted = uploadStart // #3011
	result.FilesUploaded = uploadResult.FilesUploaded
	result.BytesUploaded = uploadResult.BytesUploaded
	result.StoredBytes = uploadResult.StoredBytes
	result.ShardsCreated = uploadResult.ShardsCreated
	result.ShardIDs = uploadResult.ShardIDs
	result.ChunksCreated = uploadResult.ChunksCreated
	result.ObjectsStored = uploadResult.ObjectsStored
	result.SmallObjects = uploadResult.SmallObjects // #2275
	result.CompressionRatio = uploadResult.CompressionRatio
	result.ManifestLocation = uploadResult.ManifestLocation

	// Phase 5: Cleanup & Finalization
	m.sendProgress(ProgressUpdate{
		Phase:   PhaseCleanup,
		Message: "Finalizing migration",
	})

	// Delete original archive if requested and upload succeeded.
	//
	// #911: success of the re-upload was not enough. Hard links were dropped by the
	// extractor, symlinks are skipped by the upload scanner, and devices and FIFOs
	// can't be stored, so "success" could mean part of the archive. The original,
	// the only complete copy, was then deleted. It is deleted now only when every
	// regular file extracted from it is in the new manifest at its size, and the
	// archive held nothing the new format can't represent.
	var deleteBlocker error
	if req.DeleteOriginal && uploadResult.Success {
		deleteBlocker = verifyUploadCovers(tempDir, extractStats.Raw, uploadResult.Manifest)
		if deleteBlocker == nil && uploadResult.LeftOut != nil {
			deleteBlocker = uploadResult.LeftOut // #1766: never delete the only complete copy
		}
	}
	if uploadResult.LeftOut != nil {
		result.Errors = append(result.Errors, uploadResult.LeftOut) // #1766
	}
	if deleteBlocker != nil {
		result.OriginalDeleteRefused = deleteBlocker.Error()
		result.Errors = append(result.Errors, fmt.Errorf("original archive kept: %w", deleteBlocker))
	} else if req.DeleteOriginal && uploadResult.Success {
		if err := m.deleteOriginalArchive(ctx, source); err != nil {
			slog.Warn("failed to delete original archive",
				"bucket", source.Bucket,
				"key", source.Key,
				"error", err)
			result.Errors = append(result.Errors, fmt.Errorf("delete original: %w", err))
			result.OriginalDeleteFailed = err.Error() // #2320 review
		} else {
			result.OriginalArchiveDeleted = true
		}
	}

	// Success! A refused --delete-original is not: the caller asked for the
	// original to be gone and it isn't, so a script must not proceed as if it were.
	// #2320 review: nor is a delete of the original that failed.
	result.Success = deleteBlocker == nil && uploadResult.LeftOut == nil && result.OriginalDeleteFailed == "" // #1766
	result.Duration = time.Since(startTime)
	result.ExtractionTime = extractDuration
	result.UploadTime = uploadDuration

	m.sendProgress(ProgressUpdate{
		Phase:   PhaseComplete,
		Message: "Migration complete",
	})

	return result, nil
}

// validate performs pre-flight validation checks
func (m *Migrator) validate(ctx context.Context, req *MigrateRequest) error {
	if req.SkipValidation {
		return nil
	}

	// Parse source and destination
	source, err := ParseS3URL(req.SourceArchive)
	if err != nil {
		return fmt.Errorf("invalid source archive URL: %w", err)
	}

	dest, err := ParseS3URL(req.Destination)
	if err != nil {
		return fmt.Errorf("invalid destination URL: %w", err)
	}

	// Check source archive exists
	headOutput, err := m.s3Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(source.Bucket),
		Key:    aws.String(source.Key),
	})
	if err != nil {
		return fmt.Errorf("source archive not accessible: %w", err)
	}

	// Check destination bucket is writable
	_, err = m.s3Client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String(dest.Bucket),
	})
	if err != nil {
		return fmt.Errorf("destination bucket not accessible: %w", err)
	}

	// Check disk space if temp directory is specified
	if req.TempDir != "" {
		archiveSize := aws.ToInt64(headOutput.ContentLength)
		requiredSpace := int64(float64(archiveSize) * 1.5) // Estimate 1.5x for safety

		available, err := getAvailableDiskSpace(req.TempDir)
		if err != nil {
			slog.Warn("could not check disk space", "error", err)
		} else if available < requiredSpace {
			return fmt.Errorf("insufficient disk space: need %d bytes, have %d bytes", requiredSpace, available)
		}
	}

	// Validate shard count
	if req.ShardCount < 1 || req.ShardCount > 100 {
		return fmt.Errorf("shard count must be between 1 and 100, got %d", req.ShardCount)
	}

	// Validate compression level: 0 is content-aware selection (#1038)
	if req.CompressionLevel < 0 || req.CompressionLevel > 22 {
		return fmt.Errorf("compression level must be between 1 and 22 (or 0 for content-aware), got %d", req.CompressionLevel)
	}

	return nil
}

// extractLimit is the most bytes an extraction may write to a filesystem
// with free bytes free, or the most inodes it may create on one with free
// inodes free: 90% of them, and at least 1, since 0 is no limit (#2736,
// #2743).
func extractLimit(free int64) int64 {
	return max(free-free/10, 1)
}

// extractBlock is the least block migrate counts an extraction's files in:
// the one ext4, XFS, APFS and NTFS store a file in by default (#2743), and
// the one it counts in where it doesn't trust a filesystem's report of its
// unit: over NFS, that is the transfer size. #2761: a filesystem with
// larger clusters (exFAT and FAT up to 128 KiB, NTFS with 64 KiB) takes
// more for each small file, so where migrate trusts the report, it counts
// that (extractBlockOf, getBlockSize). The #2838 review, 2: in a regular
// file's content alone. What else an entry takes, an empty file's, a
// link's or a directory's block, counts in extractBlock
// (extraction.ExtractorConfig.EntryBlock), as v0.54.0 counted it.
const extractBlock = 4 << 10

// extractArchive downloads and extracts the archive to a temporary directory
func (m *Migrator) extractArchive(ctx context.Context, req *MigrateRequest, source *S3Location) (string, *extractionStats, error) {
	// Create temp directory
	tempDirBase := req.TempDir
	if tempDirBase == "" {
		tempDirBase = os.TempDir()
	}
	// #2800 review: read where the temp dir is made, before it is made, so a
	// full disk is refused, not failed by the mkdir with a raw ENOSPC, as it
	// was for a user whom root's reserve doesn't cover. What can't be read, or a
	// filesystem with no size (errNoSize), refuses nothing here, as below.
	if free, err := m.freeSpace(tempDirBase); err == nil && free <= 0 {
		return "", nil, noFreeBytes(tempDirBase, source)
	}

	tempDir, err := os.MkdirTemp(tempDirBase, "cargoship-migrate-*")
	if err != nil {
		return "", nil, fmt.Errorf("failed to create temp directory: %w", err)
	}

	slog.Info("extracting archive to temp directory",
		"source", req.SourceArchive,
		"temp_dir", tempDir)

	// Configure extractor
	extractorConfig := &extraction.ExtractorConfig{
		S3Client:            m.s3Client,
		Bucket:              source.Bucket,
		Key:                 source.Key,
		OutputDir:           tempDir,
		CompressionFormat:   extraction.CompressionAuto, // Auto-detect
		OverwriteExisting:   true,
		PreservePermissions: true,
		ProgressCallback: func(p extraction.ExtractProgress) {
			if !req.Quiet && m.config.ProgressCallback != nil {
				m.config.ProgressCallback(ProgressUpdate{
					Phase:                 PhaseExtraction,
					Message:               fmt.Sprintf("Extracting: %s", p.CurrentFile),
					FilesProcessed:        int64(p.FilesExtracted),
					BytesProcessed:        p.BytesExtracted,
					ThroughputBytesPerSec: float64(p.BytesExtracted) / p.ElapsedTime.Seconds(),
					Elapsed:               p.ElapsedTime,
				})
			}
		},
	}

	// #2736: nothing records what a user's archive decodes to, and a few KiB
	// of zstd can decode to GiBs, so the extraction stops once what it
	// writes passes 90% of the free space where its temp dir is. #2743: it
	// counts the 4 KiB blocks its files take, not just their bytes, and stops
	// once the files, directories and symlinks it creates pass 90% of the
	// free inodes there. #2757 review: on a filesystem with no fixed number
	// of inodes (btrfs, NTFS; round 2: APFS, ZFS and XFS), which sets no
	// entry limit, every entry counts at least a block, an empty file and a
	// hard link too, so the byte limit bounds the entries instead. Round 3:
	// judged by the filesystem's type, and one of a type migrate doesn't
	// know is bounded both ways (entryLimits). A filesystem whose metadata
	// for an entry takes more than a block isn't bounded by that. #2761: it
	// counts the blocks in the filesystem's allocation unit, where it trusts
	// the filesystem's report of it, and in 4 KiB at least.
	free, freeErr := m.freeSpace(tempDir)
	if freeErr != nil {
		slog.Warn("could not read the free space for the extraction, so what it writes is not limited",
			"temp_dir", tempDir, "error", freeErr)
	} else {
		extractorConfig.MaxBytes = extractLimit(free)
		unit, unitErr := m.blockSize(tempDir)
		if unitErr != nil {
			slog.Warn("could not read the allocation unit for the extraction, so its files count in 4 KiB blocks",
				"temp_dir", tempDir, "error", unitErr)
			unit = 0
		}
		extractorConfig.BlockSize, extractorConfig.EntryBlock = extractBlockOf(unit), extractBlock
	}
	files, ffree, kind, inodeErr := m.inodeStat(tempDir)
	var inodes int64
	if inodeErr != nil {
		slog.Warn("could not read the free inodes for the extraction, so the entries it creates are not limited",
			"temp_dir", tempDir, "error", inodeErr)
	} else {
		var limited bool
		inodes, limited, extractorConfig.EntryBlocks = entryLimits(kind, files, ffree)
		if limited && inodes == 0 {
			// #2757 review, round 4: the limit is at least 1, since 0 is
			// none, so the extraction would create an entry the filesystem
			// has no inode for, and fail with a raw ENOSPC. Round 6: only a
			// fixed table (ext2, ext3, ext4) with none free is limited so
			// (entryLimits); a type migrate doesn't know that reports none
			// free extracts, each entry counting a block.
			if cleanupErr := os.RemoveAll(tempDir); cleanupErr != nil {
				slog.Warn("failed to cleanup temp directory", "path", tempDir, "error", cleanupErr)
			}
			return "", nil, fmt.Errorf("extraction failed: no inodes are free at %s, so %q can't be extracted "+
				"there (%w is 90%% of the free inodes, one for each file, directory and symlink): free some "+
				"there, or migrate with a temp dir (--temp-dir) on a filesystem with more", tempDirBase,
				"s3://"+source.Bucket+"/"+source.Key, extraction.ErrMaxEntries)
		}
		if limited {
			extractorConfig.MaxEntries = extractLimit(inodes)
		}
	}
	if freeErr == nil && free <= 0 {
		// #2800: the limit is at least 1, since 0 is none, so the extraction
		// began, and its empty files, which counted no bytes before #2757's
		// blocks, extracted until the filesystem refused one with a raw
		// ENOSPC part-way. Free space
		// read as none refuses, or as less, as FreeBSD's f_bavail is once
		// root has used its reserve; free space that can't be read refuses
		// nothing, as the #2757 review's inodes don't. Nor does a
		// filesystem that reports no size (errNoSize, the #2800 review),
		// whose free space isn't known: it is bounded by nothing, as v0.54.0
		// extracted there. The free space is read before the temp dir is
		// made too (the #2800 review); this is for a disk the mkdir filled.
		if cleanupErr := os.RemoveAll(tempDir); cleanupErr != nil {
			slog.Warn("failed to cleanup temp directory", "path", tempDir, "error", cleanupErr)
		}
		return "", nil, noFreeBytes(tempDirBase, source)
	}

	extractor, err := extraction.NewExtractor(extractorConfig)
	if err != nil {
		if cleanupErr := os.RemoveAll(tempDir); cleanupErr != nil {
			slog.Warn("failed to cleanup temp directory", "path", tempDir, "error", cleanupErr)
		}
		return "", nil, fmt.Errorf("failed to create extractor: %w", err)
	}

	// Extract the archive
	stats, err := extractor.Extract(ctx)
	if err != nil {
		// Cleanup temp directory on failure
		if cleanupErr := os.RemoveAll(tempDir); cleanupErr != nil {
			slog.Warn("failed to cleanup temp directory", "path", tempDir, "error", cleanupErr)
		}
		switch {
		case errors.Is(err, extraction.ErrMaxBytes):
			err = fmt.Errorf("%w; the limit is 90%% of the %d bytes free at %s: free space there, or migrate with "+
				"a temp dir (--temp-dir) on a disk with more", err, free, tempDirBase)
		case errors.Is(err, extraction.ErrMaxEntries):
			err = fmt.Errorf("%w; the limit is 90%% of the %d inodes free at %s, one for each file, directory and "+
				"symlink: free some there, or migrate with a temp dir (--temp-dir) on a filesystem with more", err,
				inodes, tempDirBase)
		case errors.Is(err, extraction.ErrDecodeLimit):
			// #2744 review: free space isn't what such an archive needs.
			err = fmt.Errorf("%w; the byte limit is 90%% of the %d bytes free at %s. An archive whose tar stream "+
				"holds that much more than the entries it extracts is damaged or isn't what it seems: list it "+
				"(tar -tvf) before you migrate it", err, free, tempDirBase)
		}
		return "", nil, fmt.Errorf("extraction failed: %w", err)
	}

	extractStats := &extractionStats{
		FilesExtracted: int64(stats.FilesExtracted),
		BytesExtracted: stats.BytesExtracted,
		Raw:            stats,
	}

	slog.Info("extraction complete",
		"files", extractStats.FilesExtracted,
		"bytes", extractStats.BytesExtracted,
		"temp_dir", tempDir)

	return tempDir, extractStats, nil
}

// noFreeBytes is the refusal of an extraction of source to a temp dir under
// base, where no bytes are free (#2800).
func noFreeBytes(base string, source *S3Location) error {
	return fmt.Errorf("extraction failed: no bytes are free at %s, so %q can't be extracted there (%w is 90%% "+
		"of the bytes free): free space there, or migrate with a temp dir (--temp-dir) on a disk with more", base,
		"s3://"+source.Bucket+"/"+source.Key, extraction.ErrMaxBytes)
}

// pipelineConfig is the PipelineConfig a migration uploads sourcePath with. It
// starts from pipeline.DefaultUploadConfig, like every archive-writing command
// (#1038): this literal used to leave out per-file checksums and frames, so a
// migrated archive couldn't be verified file by file before --delete-original
// removed the source, and it dropped --compression-level. A level of 0 keeps
// content-aware compression; 1-22 pins every chunk to it (#316).
func (m *Migrator) pipelineConfig(req *MigrateRequest, dest *S3Location, sourcePath string) *pipeline.PipelineConfig {
	cfg := pipeline.DefaultUploadConfig()
	// #1811: migrate re-packs an archive into compressed, sharded chunks, as
	// its help says, whatever its size. Automatic direct mode stored a small
	// archive's files as one object each, uncompressed and in no shard.
	pipeline.DisableAutoDirectUpload(cfg)
	cfg.ScannerWorkers = 4
	cfg.ArchiverWorkers = 4
	cfg.UploaderWorkers = 4
	cfg.S3Bucket = dest.Bucket
	cfg.S3Prefix = manifest.NormalizePrefix(dest.Key) // #1012: one form for every key
	cfg.S3Region = req.Region
	cfg.S3Client = m.s3Client
	cfg.S3StorageClass = req.StorageClass
	cfg.KMSKeyID = req.KMSKeyID // #1459
	cfg.CompressionLevel = req.CompressionLevel

	// CargoHold sharding
	cfg.EnableArchiverSharding = true
	cfg.ShardCount = req.ShardCount

	cfg.EnablePartialManifest = true
	cfg.SourcePath = sourcePath
	cfg.CleanupOnFailure = true

	// Progress tracking
	cfg.EnableProgress = !req.Quiet
	cfg.Quiet = req.Quiet // #1254
	cfg.ProgressInterval = 100 * time.Millisecond
	return cfg
}

// uploadCargoHold uploads the extracted files using the CargoHold pipeline
func (m *Migrator) uploadCargoHold(ctx context.Context, req *MigrateRequest, dest *S3Location, sourcePath string) (*uploadStats, error) {
	slog.Info("uploading to CargoHold format",
		"destination", req.Destination,
		"shards", req.ShardCount)

	// Create and run pipeline
	cfg := m.pipelineConfig(req, dest, sourcePath)
	pipe, err := pipeline.NewPipeline(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create pipeline: %w", err)
	}
	defer func() { _ = pipe.Close() }() // #3155 review, round 3: the lock of its upload's runs (#3137)

	if m.config != nil && m.config.UploadStarting != nil {
		m.config.UploadStarting(cfg.UploadID) // #2880 review
	}
	result, err := pipe.Run(ctx, sourcePath)
	if m.config != nil && m.config.UploadRan != nil {
		m.config.UploadRan(result) // #2880 review
	}
	if stopped := interruptedUpload(ctx, result, err); stopped != nil {
		return nil, stopped // #2314
	}
	if err != nil {
		return nil, fmt.Errorf("pipeline run failed: %w", err)
	}

	if !result.Success {
		// #2314 review: the final manifest may be stored (#1622). Nothing was
		// deleted, and the failure was "pipeline completed with errors: 1
		// errors", which named neither, so a re-run stored a second upload.
		for _, rerr := range result.Errors {
			var u *pipeline.ManifestUnconfirmedError
			if errors.As(rerr, &u) {
				return nil, &UnconfirmedUploadError{UploadID: result.UploadID, Err: u}
			}
		}
		// #1359: and what the cleanup left in S3.
		if cerr := result.CleanupError(); cerr != nil {
			return nil, fmt.Errorf("pipeline completed with errors: %d errors; %w", len(result.Errors), cerr)
		}
		return nil, fmt.Errorf("pipeline completed with errors: %d errors", len(result.Errors))
	}

	// Build upload stats. #1798 review round 1: the shards are the ones the
	// chunks are in. They were reported as --shard-count, though an archive
	// with fewer chunks than that uses fewer shards.
	stored := pipe.GetManifest()
	shardIDs := chunkShards(stored)
	stats := &uploadStats{
		Success:          result.Success,
		UploadID:         result.UploadID,
		FilesUploaded:    result.TotalFiles,
		BytesUploaded:    result.TotalBytes, // Uncompressed bytes
		StoredBytes:      result.StoredBytes(),
		ShardsCreated:    len(shardIDs),
		ShardIDs:         shardIDs,
		ChunksCreated:    result.TotalChunks,
		ObjectsStored:    result.StoredObjects(),
		SmallObjects:     result.SmallObjects(),
		CompressionRatio: 0.0, // Not directly available from Result
		ManifestLocation: fmt.Sprintf("s3://%s/%s", dest.Bucket,
			manifest.UploadKey(dest.Key, result.UploadID, manifest.ManifestFileNameGZ)),
		Manifest: stored,
		LeftOut:  result.SkippedError(),
	}

	slog.Info("upload complete",
		"upload_id", stats.UploadID,
		"files", stats.FilesUploaded,
		"bytes", stats.BytesUploaded,
		"shards", stats.ShardsCreated,
		"chunks", stats.ChunksCreated)

	return stats, nil
}

// InterruptedUploadError is a migration whose upload a cancel of its context
// stopped, as the CLI's SIGINT or SIGTERM handler cancels it (#2314). The
// upload keeps what it stored, its partial manifest and its local resume
// state, as an interrupted `cargoship upload` does; the extracted files are
// removed unless KeepTemp. It unwraps to the context's cause, so
// errors.Is(err, context.Canceled) holds for a plain cancel.
//
// The upload's failure was "pipeline completed with errors: N errors", which
// wrapped neither the cancel nor the upload ID, so a caller could tell an
// interruption from a failure of its own only by its signal handler, and
// couldn't name the upload left in S3.
//
// #3160: Manifest is set when the cancel stopped the write of the upload's
// final manifest, which S3 may yet store. Migrate then keeps the extracted
// files, KeepTemp or not, and the resume state, so `cargoship resume` can
// finish the upload: the one way on that deletes nothing.
type InterruptedUploadError struct {
	UploadID string
	Cause    error
	Manifest *pipeline.ManifestWriteInterruptedError
}

// Error names the upload and the cause, and the manifest S3 may yet store.
func (e *InterruptedUploadError) Error() string {
	if e.Manifest != nil {
		return fmt.Sprintf("upload %s interrupted: %v, as it wrote its final manifest, which S3 may yet store at "+
			"s3://%s/%s", e.UploadID, e.Cause, e.Manifest.Bucket, e.Manifest.Key)
	}
	return fmt.Sprintf("upload %s interrupted: %v", e.UploadID, e.Cause)
}

// Unwrap returns the context's cause.
func (e *InterruptedUploadError) Unwrap() error { return e.Cause }

// interruptedUpload returns the *InterruptedUploadError of a pipeline run
// that returned result and runErr when a cancel of ctx stopped it, and nil
// for a run that succeeded or failed on its own. A run stopped for the
// cancel finds ctx done and is marked interrupted (pipeline.Result
// Interrupted); one that failed otherwise as the cancel came returns its own
// error. A cancel that stopped the write of the final manifest, which S3
// may yet store, sets Manifest (#3160).
func interruptedUpload(ctx context.Context, result *pipeline.Result, runErr error) error {
	if result == nil || !result.Interrupted || ctx.Err() == nil || (runErr != nil && !errors.Is(runErr, context.Canceled)) {
		return nil
	}
	stopped := &InterruptedUploadError{UploadID: result.UploadID, Cause: context.Cause(ctx)}
	for _, rerr := range result.Errors {
		if errors.As(rerr, &stopped.Manifest) {
			break
		}
	}
	return stopped
}

// extractedFiles is the directory a migration extracted its archive into,
// tempDir, which it removes when it is done unless it keeps the files.
type extractedFiles struct {
	dir  string
	keep bool // KeepTemp, or a failure that keeps them (kept)
}

// kept is err, the failure of the migration once it extracted the archive,
// in a *KeptFilesError when the files are kept: with KeepTemp (#2314
// review), whose failure named nothing, and the error of a signal before
// the upload stored anything said they were removed.
//
// #3136 review, round 1: an upload whose final manifest may or may not be
// stored (UnconfirmedUploadError) keeps them too, KeepTemp or not, and its
// resume state, so `cargoship resume` can finish it: the one way on that
// deletes nothing. A manifest S3 got and didn't answer can be stored after
// a read found nothing at its key, and a delete of the upload, the way on
// without the files, removed what it then names.
//
// #3160: and so does an upload a cancel stopped as it wrote its final
// manifest, which S3 may yet store (InterruptedUploadError.Manifest).
func (f *extractedFiles) kept(err error) error {
	var stopped *InterruptedUploadError
	if f.keep || errors.As(err, new(*UnconfirmedUploadError)) || errors.As(err, &stopped) && stopped.Manifest != nil {
		f.keep = true
		return &KeptFilesError{Dir: f.dir, Err: err}
	}
	return err
}

// remove removes the extracted files, unless they are kept, and records a
// removal that failed in result.
func (f *extractedFiles) remove(result *MigrateResult) {
	if f.keep {
		return
	}
	if err := os.RemoveAll(f.dir); err != nil {
		slog.Warn("failed to cleanup temp directory",
			"path", f.dir,
			"error", err)
		result.Errors = append(result.Errors, fmt.Errorf("cleanup: %w", err))
	}
}

// UnconfirmedUploadError is a migration whose upload's final manifest may or
// may not be stored (#1622): its write failed, and reading it back failed
// too, or found nothing there while an attempt S3 didn't refuse can still be
// stored (#3136). Nothing was deleted, and the original archive is kept.
// UploadID names the upload, so the caller can say how to finish it before a
// re-run stores the archive again as a second upload (#2314 review). Migrate
// returns it in a *KeptFilesError, KeepTemp or not: the extracted files and
// the upload's resume state are kept, for `cargoship resume` (#3136 review).
type UnconfirmedUploadError struct {
	UploadID string
	Err      *pipeline.ManifestUnconfirmedError
}

// Error names the upload and says its manifest is unconfirmed.
func (e *UnconfirmedUploadError) Error() string {
	return fmt.Sprintf("upload %s: %v", e.UploadID, e.Err)
}

// Unwrap returns the pipeline's *pipeline.ManifestUnconfirmedError.
func (e *UnconfirmedUploadError) Unwrap() error { return e.Err }

// KeptFilesError is the failure, or the interruption, of a migration with
// KeepTemp after it extracted the archive: Dir holds the extracted files,
// which are kept (#2314 review). So is the failure of one whose upload's
// final manifest may or may not be stored (UnconfirmedUploadError), KeepTemp
// or not (#3136 review).
type KeptFilesError struct {
	Dir string
	Err error
}

// Error is the failure's, and where the extracted files are kept.
func (e *KeptFilesError) Error() string {
	return fmt.Sprintf("%v; the extracted files are kept in %s", e.Err, e.Dir)
}

// Unwrap returns the failure.
func (e *KeptFilesError) Unwrap() error { return e.Err }

// chunkShards returns the shards m's chunks are in, ascending, each once.
func chunkShards(m *manifest.Manifest) []int {
	if m == nil {
		return nil
	}
	seen := map[int]bool{}
	var ids []int
	for _, c := range m.Chunks {
		if !seen[c.ShardID] {
			seen[c.ShardID] = true
			ids = append(ids, c.ShardID)
		}
	}
	slices.Sort(ids)
	return ids
}

// deleteOriginalArchive deletes the source archive from S3
func (m *Migrator) deleteOriginalArchive(ctx context.Context, source *S3Location) error {
	slog.Info("deleting original archive",
		"bucket", source.Bucket,
		"key", source.Key)

	_, err := m.s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(source.Bucket),
		Key:    aws.String(source.Key),
	})
	if err != nil {
		return fmt.Errorf("failed to delete original archive: %w", err)
	}

	return nil
}

// EstimateMigration estimates the cost and resources for a migration
func (m *Migrator) EstimateMigration(ctx context.Context, req *MigrateRequest, source *S3Location) (*DryRunEstimate, error) {
	// Get source archive metadata
	headOutput, err := m.s3Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(source.Bucket),
		Key:    aws.String(source.Key),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get archive metadata: %w", err)
	}

	archiveSize := aws.ToInt64(headOutput.ContentLength)

	// Estimate uncompressed size (assume 3x compression ratio for zstd)
	estimatedUncompressed := archiveSize * 3

	// Calculate temp disk space requirement (1.5x safety margin)
	tempDiskRequired := int64(float64(estimatedUncompressed) * 1.5)

	// Check available disk space
	tempDirBase := req.TempDir
	if tempDirBase == "" {
		tempDirBase = os.TempDir()
	}
	// The #2800 review: as extractArchive reads it. A filesystem with no size
	// (errNoSize) has no known free space, and migrate extracts there with no
	// byte limit, so it doesn't stop the migration. One whose free space
	// can't be read does, as migrate can't make its temp dir there either.
	availableDisk, diskErr := m.freeSpace(tempDirBase)
	var diskUnknown string
	if diskErr != nil {
		availableDisk, diskUnknown = 0, diskErr.Error()
	}
	noSize := errors.Is(diskErr, errNoSize)

	// #1443: priced in the request's class by m's Pricer, from the one table
	// (#237) or live, net of the contract pricing. Storage was STANDARD at
	// $0.023 whatever the class, and the upload line ShardCount x $0.005, a
	// price per 1,000 PUTs charged once per shard.
	class := awsconfig.StorageClassStandard
	if req.StorageClass != "" {
		if class, err = pricingfallback.ParseStorageClass(req.StorageClass); err != nil {
			return nil, fmt.Errorf("invalid storage class: %w", err)
		}
	}
	// One chunk per 100 MB, at least one, as the budget gate estimates.
	chunks := max(int(estimatedUncompressed/(100*1024*1024)), 1)
	const gib = 1024 * 1024 * 1024
	p := m.pricer()
	downloadCost := p.EgressRate(ctx).Cost(float64(archiveSize) / gib).NetCost
	uploadCost := p.PutRequestRate(ctx, class).Cost(float64(chunks) / 1000).NetCost
	storageCost := p.StorageRate(ctx, class).Cost(float64(estimatedUncompressed) / gib).NetCost

	// Estimate duration (assume 10 MB/s download, 20 MB/s upload per shard)
	downloadTime := time.Duration(archiveSize/10/1024/1024) * time.Second
	uploadTime := time.Duration(estimatedUncompressed/(20*int64(req.ShardCount))/1024/1024) * time.Second
	estimatedDuration := downloadTime + uploadTime

	// Build estimate
	estimate := &DryRunEstimate{
		SourceArchiveSize:         archiveSize,
		EstimatedUncompressedSize: estimatedUncompressed,
		TempDiskSpaceRequired:     tempDiskRequired,
		AvailableDiskSpace:        availableDisk,
		DiskSpaceUnknown:          diskUnknown,
		EstimatedShards:           req.ShardCount,
		EstimatedChunks:           chunks, // 100MB per chunk estimate
		StorageClass:              string(class),
		EstimatedDownloadCost:     downloadCost,
		EstimatedUploadCost:       uploadCost,
		EstimatedStorageCost:      storageCost,
		EstimatedDuration:         estimatedDuration,
		CanProceed:                noSize || diskErr == nil && availableDisk >= tempDiskRequired,
		Warnings:                  make([]string, 0),
	}

	// Add warnings
	switch {
	case noSize:
		estimate.Warnings = append(estimate.Warnings,
			fmt.Sprintf("The free disk space at %s isn't known (%v): migrate extracts there with no byte limit, so "+
				"make sure it has room for about %.1f GB", tempDirBase, diskErr,
				float64(estimate.TempDiskSpaceRequired)/(1024*1024*1024)))
	case diskErr != nil:
		estimate.Warnings = append(estimate.Warnings,
			fmt.Sprintf("The free disk space at %s can't be read: %v", tempDirBase, diskErr))
	case estimate.AvailableDiskSpace < estimate.TempDiskSpaceRequired:
		estimate.Warnings = append(estimate.Warnings,
			fmt.Sprintf("Insufficient disk space: need %d GB, have %d GB",
				estimate.TempDiskSpaceRequired/(1024*1024*1024),
				estimate.AvailableDiskSpace/(1024*1024*1024)))
	}

	if estimate.EstimatedUncompressedSize > 1024*1024*1024*1024 { // 1TB
		estimate.Warnings = append(estimate.Warnings,
			"Large archive (>1TB) may require significant time and resources")
	}

	return estimate, nil
}

// sendProgress sends a progress update to the callback if configured
func (m *Migrator) sendProgress(update ProgressUpdate) {
	if m.config != nil && m.config.ProgressCallback != nil {
		m.config.ProgressCallback(update)
	}
}

// buildDryRunResult builds a result for dry run mode
func (m *Migrator) buildDryRunResult(estimate *DryRunEstimate) *MigrateResult {
	return &MigrateResult{
		Success: estimate.CanProceed,
		// Other fields not applicable for dry run
	}
}

// ParseS3URL parses an S3 URL into components
func ParseS3URL(s3url string) (*S3Location, error) {
	if !strings.HasPrefix(s3url, "s3://") {
		return &S3Location{IsValid: false}, fmt.Errorf("URL must start with s3://")
	}

	// Remove s3:// prefix
	path := strings.TrimPrefix(s3url, "s3://")

	// Split into bucket and key
	parts := strings.SplitN(path, "/", 2)
	if len(parts) < 1 || parts[0] == "" {
		return &S3Location{IsValid: false}, fmt.Errorf("invalid S3 URL: missing bucket")
	}

	location := &S3Location{
		Bucket:  parts[0],
		IsValid: true,
	}

	if len(parts) > 1 {
		location.Key = parts[1]
	}

	return location, nil
}

// getAvailableDiskSpace is implemented in platform-specific files:
// - disk_space_unix.go for Unix systems
// - disk_space_windows.go for Windows

// extractionStats contains statistics from the extraction phase
type extractionStats struct {
	FilesExtracted int64
	BytesExtracted int64
	Raw            *extraction.ExtractionStats // the extractor's full stats (#911)
}

// extractedMembers is the pipeline.ArchiveMembers of the files extracted
// under dir, files of them, which the upload archives (#1970): a scan of
// dir, or, when it can't be scanned, files with the longest name a path can
// be (pipeline.UnknownMemberName). The upload then says what it can't read.
// frameSize is the size of the frames the upload cuts (#2097 re-review).
func extractedMembers(dir string, files, frameSize int64) pipeline.ArchiveMembers {
	m := pipeline.ArchiveMembers{Files: files, LongestName: pipeline.UnknownMemberName}
	if scanned, err := manifest.ScanLocalFiles(dir); err == nil {
		m = pipeline.ArchiveMembersOf(dir, scanned)
	}
	m.FrameSize = frameSize
	return m
}

// uploadStats contains statistics from the upload phase
type uploadStats struct {
	Success          bool
	UploadID         string
	FilesUploaded    int64
	BytesUploaded    int64
	StoredBytes      int64 // pipeline.Result.StoredBytes (#1702)
	ShardsCreated    int
	ShardIDs         []int // the shards the chunks are in, ascending
	ChunksCreated    int
	ObjectsStored    int64 // pipeline.Result.StoredObjects (#1294)
	CompressionRatio float64
	ManifestLocation string
	Manifest         *manifest.Manifest // the uploaded manifest, for verification (#911)
	// LeftOut names the extracted files the upload left out because they
	// vanished, were replaced, or changed while they were read (#1766): the
	// manifest records the rest, so the migration isn't a success.
	LeftOut *pipeline.SkippedFilesError
	// SmallObjects is pipeline.Result.SmallObjects (#2275).
	SmallObjects *pricingfallback.SmallObjects
}
