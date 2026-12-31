package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	tmtypes "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager/types"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"
	"go.opentelemetry.io/otel/trace"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/sourcefs"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	s3transport "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/observability/tracing"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

func init() {
	// Issue #34 Phase 4.2: Optimized GC tuning for reduced pause times
	// Configure GC for optimal pipeline performance
	// Default: GOGC=100 (GC runs when heap grows 100% from previous GC)
	//
	// For CargoShip pipeline:
	// - Memory is dominated by AWS SDK (256MB), zstd (226MB), I/O (320MB) = 92% unavoidable
	// - Setting GOGC=200 (was 150) reduces GC frequency, improving throughput with minimal memory increase
	// - GOMEMLIMIT provides soft memory ceiling for more predictable behavior
	// - Users can override with GOGC/GOMEMLIMIT environment variables
	//
	// Override priority:
	// 1. GOGC env var (user control)
	// 2. GOMEMLIMIT env var (Go 1.19+, soft memory target)
	// 3. Default: GOGC=200, GOMEMLIMIT=6GB (optimized for throughput)

	// Set GOMEMLIMIT if not already set (Go 1.19+)
	// Default to 6GB soft limit (suitable for systems with 8GB+ RAM)
	if os.Getenv("GOMEMLIMIT") == "" {
		const defaultMemLimit = 6 * 1024 * 1024 * 1024 // 6GB
		debug.SetMemoryLimit(defaultMemLimit)
	}

	// Set GOGC if not already set
	if os.Getenv("GOGC") == "" {
		// Issue #34 Phase 4.2: Increased from 150 to 200 for better throughput
		debug.SetGCPercent(200)
	}

	// Respect user's GOGC setting if explicitly set to "off"
	if gogc := os.Getenv("GOGC"); gogc == "off" {
		debug.SetGCPercent(-1) // Disable automatic GC
	} else if gogc != "" {
		// User specified custom GOGC value
		if val, err := strconv.Atoi(gogc); err == nil {
			debug.SetGCPercent(val)
		}
	}
}

// NewPipeline creates a new streaming pipeline
func NewPipeline(config *PipelineConfig) (*Pipeline, error) {
	if config == nil {
		return nil, fmt.Errorf("pipeline config cannot be nil")
	}
	// #1628: the chunker splits a file larger than a chunk into parts, but
	// the archiver stores each file whole, so every part's chunk failed with
	// "changed size since the scan" and no version holding a split file was
	// stored. Balance and restore don't read parts either. No CargoShip
	// command sets it; a library caller is told.
	if config.ChunkingConfig != nil && config.ChunkingConfig.EnableFileSplitting {
		return nil, fmt.Errorf("file splitting isn't supported: ChunkingConfig.EnableFileSplitting is set, and an " +
			"upload stores each file whole, in one chunk (#1628)")
	}

	// Apply defaults if not specified
	// Note: CLI now uses adaptive scaling to set these values explicitly
	// These defaults only apply when using the library directly
	if config.ScannerWorkers == 0 {
		config.ScannerWorkers = 4
	}
	if config.ArchiverWorkers == 0 {
		config.ArchiverWorkers = 8
	}
	if config.UploaderWorkers == 0 {
		config.UploaderWorkers = 4
	}
	if config.ChunkBufferSize == 0 {
		config.ChunkBufferSize = 100
	}
	if config.ArchiveBufferSize == 0 {
		config.ArchiveBufferSize = 100 // Increased from 50 for better parallelism
	}
	if config.ResultBufferSize == 0 {
		config.ResultBufferSize = 200 // Increased from 100 for better flow
	}
	if config.ProgressInterval == 0 {
		config.ProgressInterval = time.Second
	}

	// Local state persistence defaults (Issue #119)
	if config.LocalStateSaveInterval == 0 {
		config.LocalStateSaveInterval = 30 * time.Second
	}
	// EnableLocalState defaults to true if using real S3. #1722: a resumed run
	// too; it was off in ResumeMode, so a resumed run never saved its
	// progress, and `resume list` and the prompt's <1% rule read the first
	// run's however far the resumed one got.
	if config.UseRealS3 {
		config.EnableLocalState = true
	}

	// Multi-prefix optimization defaults (Phase 3)
	if config.ShardCount == 0 {
		config.ShardCount = 8 // Default: 8 shards for parallel S3 uploads
	}
	if config.WorkersPerPrefix == 0 {
		config.WorkersPerPrefix = 2 // Default: 2 workers per prefix
	}
	if config.UploadID == "" {
		// The UTC date and 64 random bits, e.g. 20261203-9f3a6c2e1b0d4f57 (#1436:
		// it was 32 bits). Run refuses an ID already in use.
		id, err := manifest.NewUploadID(time.Now())
		if err != nil {
			return nil, err
		}
		config.UploadID = id
	}
	// Multi-prefix upload is the default: DefaultUploadConfig sets
	// EnableMultiPrefix, and every upload the CLI runs is built from it.
	// NewPipeline leaves the field as given, so a PipelineConfig not built
	// from it that doesn't set the field uploads through the single-prefix
	// uploader (S3UploaderStage), as some of this package's tests do (#2013).

	// Phase 3.3: Compressed-aware chunking defaults (opt-in for now)
	if config.MaxPaddingRatio == 0 {
		config.MaxPaddingRatio = 0.25 // Default: 25% max padding overhead
	}
	// EnableCompressedAwareChunking and EnableArchivePadding are false by default (opt-in)
	// ForceChunkSizeMB defaults to 0 (use adaptive sizing)

	applyDirectUploadDefaults(config)

	ctx, cancel := context.WithCancel(context.Background())

	p := &Pipeline{
		ctx:    ctx,
		cancel: cancel,
		config: config,

		// Create channels
		chunkChan:   make(chan *Job, config.ChunkBufferSize),
		archiveChan: make(chan *Job, config.ArchiveBufferSize),
		resultChan:  make(chan *Job, config.ResultBufferSize),

		// Progress tracking
		progress: &ProgressTracker{
			progress: Progress{
				StartTime: time.Now(),
			},
		},

		errors: []error{},

		firstStored: make(chan struct{}),
		saversStop:  make(chan struct{}),
	}

	// Initialize tracer if enabled (Issue #155)
	if config.EnableTracing {
		if config.Tracer != nil {
			p.tracer = config.Tracer
		} else {
			p.tracer = tracing.NewPipelineTracer()
		}
	}

	// Initialize manifest builder if enabled and using real S3
	if config.EnableManifest && config.UseRealS3 {
		var builder *manifest.Builder
		var err error

		// Issue #157: Resume mode - load existing partial manifest
		if config.ResumeMode && config.ResumeUploadID != "" {
			// #904: a completed upload has nothing to resume. Resuming one used to
			// fall through to a fresh upload under the SAME ID, overwriting the
			// finished archive's chunks and manifest.
			if err := refuseCompletedResume(ctx, config.S3Client.(*s3.Client), config.S3Bucket,
				config.S3Prefix, config.ResumeUploadID); err != nil {
				return nil, err
			}
			if err := refuseOtherSpelling(ctx, config); err != nil { // #2381
				return nil, err
			}
			p.names = resumeNames(config) // #2381 review: read once, for the check below, deleteReplaced and the sweep
			// Download partial manifest from S3. #913: an --encrypt-manifest
			// upload's partial is encrypted, so read it with the KMS client.
			// #2364: and only one sealed under the upload's key is trusted.
			var partialManifest *manifest.Manifest
			var downloadErr error
			if config.EncryptManifest {
				kmsClient, ok := config.KMSClient.(*kms.Client)
				if !ok || kmsClient == nil || config.KMSKeyID == "" {
					return nil, fmt.Errorf("resuming an --encrypt-manifest upload needs its KMS key and client")
				}
				partialManifest, downloadErr = manifest.DownloadPartialManifestSealedUnder(ctx, config.S3Client.(*s3.Client),
					kmsClient, config.S3Bucket, config.S3Prefix, config.ResumeUploadID, config.KMSKeyID)
			} else {
				partialManifest, downloadErr = manifest.DownloadPartialManifestFromS3(
					ctx,
					config.S3Client.(*s3.Client),
					config.S3Bucket,
					config.S3Prefix,
					config.ResumeUploadID,
				)
				// Without the KMS settings an encrypted partial is invisible here,
				// and the resume would restart the upload in plaintext under the
				// same ID. #2403 review item 1: and it was looked for only when
				// there was no plaintext partial, so one planted beside it,
				// recording no encryption, resumed the upload in plaintext.
				if downloadErr == nil || isNoSuchKeyErr(downloadErr) {
					if sealed := encryptedPartialKey(ctx, config.S3Client.(*s3.Client), config.S3Bucket, config.S3Prefix,
						config.ResumeUploadID); sealed != "" {
						// #2403 review round 2, item 2: the local state can
						// say the upload wasn't started so, and then the two
						// disagree. Resuming with the KMS settings, as this
						// said to, was refused too.
						if stateRecordsPlaintext(config) {
							return nil, StrayEncryptedPartial(config.ResumeUploadID, config.S3Bucket, sealed)
						}
						beside := ""
						if downloadErr == nil {
							beside = fmt.Sprintf(". Its partial manifest is encrypted, s3://%s/%s; the plaintext one "+
								"beside it (%s) is not read: nothing authenticates it, and anyone who may write to the "+
								"bucket can store one", config.S3Bucket, sealed, manifest.PartialManifestFileNameGZ)
						}
						return nil, fmt.Errorf("upload %s was started with --encrypt-manifest%s; resume it with the same "+
							"KMS settings (refusing to write its manifest in plaintext)", config.ResumeUploadID, beside)
					}
				}
			}
			if downloadErr == nil && partialManifest.Encryption != nil &&
				partialManifest.Encryption.ManifestEncrypted && !config.EncryptManifest {
				// The upload was started with --encrypt-manifest; resuming it
				// without would write its manifest in plaintext.
				return nil, fmt.Errorf("upload %s was started with --encrypt-manifest; resume it with the same KMS settings "+
					"(refusing to write its manifest in plaintext)", config.ResumeUploadID)
			}
			switch {
			case downloadErr == nil:
				// #1435: only an upload of this source to this destination. Any
				// other one used to be finished with this source's files.
				if err := refuseOtherTarget(partialManifest, config); err != nil {
					return nil, err
				}
				// #2381 review: a pruned upload whose partial manifest was left.
				if err := refuseNamedResume(ctx, config, p.names, true); err != nil {
					return nil, err
				}
				p.resumeSource = partialManifest.SourcePath
				p.partialStored.Store(true) // #2392 review: an earlier run's
				// Create builder from existing manifest
				builder, err = manifest.NewBuilderFromExisting(partialManifest)
				if err != nil {
					return nil, fmt.Errorf("failed to create builder from existing manifest: %w", err)
				}
				// Override UploadID with the resumed upload ID
				config.UploadID = config.ResumeUploadID
				// #1959 review round 2: the deletions a resume worked out again
				// replace the interrupted run's, which the partial records.
				if config.ResumeReplanned {
					builder.SetDeletedPaths(config.DeletedPaths)
				}
				keepStoredTransferMode(config, partialManifest) // #1338
				keepStoredShardCount(config, partialManifest)   // #1439
				// #1359: with no mode recorded and nothing stored, the objects say.
				keepListedTransferMode(ctx, config.S3Client.(*s3.Client), config, config.ResumeUploadID)
				// #1318: count the stored files; a direct upload's partial manifest
				// also lists the files it scanned but hadn't stored.
				termsafe.Printf("📦 Resuming upload %s (%d files, %d chunks already uploaded)\n",
					config.ResumeUploadID, builder.StoredFileCount(), len(partialManifest.Chunks))
			case isNoSuchKeyErr(downloadErr):
				// #119: no saved progress in S3 — the run was interrupted before
				// the first partial-manifest save, or already completed. Resume as
				// a fresh upload under the resume ID rather than failing hard.
				if err := refuseNamedResume(ctx, config, p.names, false); err != nil { // #2381
					return nil, err
				}
				termsafe.Printf("📦 No saved progress for %s in S3 — starting a fresh upload.\n", config.ResumeUploadID)
				config.UploadID = config.ResumeUploadID
				config.ResumeMode = false
				// #1359: an object the interrupted run's first PUT stored, which no
				// partial manifest records (none is saved before something is
				// stored), is overwritten by this run only in the same mode.
				keepListedTransferMode(ctx, config.S3Client.(*s3.Client), config, config.ResumeUploadID)
			default:
				return nil, fmt.Errorf("failed to download partial manifest for resume: %w", downloadErr)
			}
		}

		if builder == nil {
			// Normal mode (or resume with no saved progress) - create new builder
			builder, err = manifest.NewBuilder(
				config.UploadID,
				recordedSourcePath(config.SourcePath), // #1047, #1782: the form the file paths take
				config.S3Bucket,
				config.S3Prefix,
				config.S3Region,
			)
			if err != nil {
				return nil, fmt.Errorf("failed to create manifest builder: %w", err)
			}

			// #1447: the level and ratio are measured: each stored chunk records
			// its level (RecordChunkLevel), and Finalize the ratio. They were left
			// at 3 and 1.0, which a reader can't tell from a real result.
			builder.SetCompression("zstd", 0, 0)

			// Set shard count for manifest
			builder.SetShardCount(config.ShardCount)

			// Set sync info for incremental sync (Issue #148)
			if config.SyncType != "" {
				builder.SetSyncInfo(config.SyncType, config.PreviousUploadID)
			}
			// Record deletions for the chain-merge tombstone set (Issue #555).
			if len(config.DeletedPaths) > 0 {
				builder.SetDeletedPaths(config.DeletedPaths)
			}
			// #1757: so prune knows whether the dataset drops deleted files.
			if config.TrackDeletes != nil {
				builder.SetTrackDeletes(*config.TrackDeletes)
			}
			// #1890 review round 3: so prune knows which line a full
			// version continues.
			builder.SetReplaces(config.Replaces)
			// #3053: and the time a read counts that version from.
			builder.SetNotBefore(config.NotBefore)

			// #521: dataset-versioning identity. An explicit DatasetID (threaded
			// from sync, inherited from the predecessor) is used as-is; otherwise
			// this upload starts a new dataset and is its own chain root (v1).
			if config.DatasetID != "" {
				builder.SetDatasetInfo(config.DatasetID, config.VersionOrdinal)
			} else {
				builder.SetDatasetInfo(config.UploadID, 1)
			}

			// Set encryption info (Issue #163)
			if config.KMSKeyID != "" || config.EncryptManifest {
				builder.SetEncryption(config.KMSKeyID, config.EncryptManifest)
			}

			// Writer isolation attribution (Issue #520). The writers/<id>/ key
			// segment is already folded into S3Prefix by the CLI (WriterPrefix); here
			// we only record the identity in the manifest and mark the format feature.
			if config.WriterID != "" {
				builder.SetWriterID(config.WriterID)
			}
			// #1359: the link the source was given as, when it was one.
			builder.SetSourceLink(filepath.ToSlash(config.SourceLink))
			// #2297: how the source compares names, so a merge of the
			// chain finds a type change whose names differ only in case.
			// #2273 review: through the root the caller holds, when it
			// holds one, as the run reads the source through it.
			builder.SetSourceFoldsCase(probeSourceCase(config))
		}

		p.manifestBuilder = builder
		if config.ResumeMode {
			// #904: what the interrupted run stored, for content-based chunk skipping
			// and for numbering new chunks clear of the stored ones.
			p.resumeIdx = newResumeIndex(builder.Build())
		}
	}

	// Initialize deduplication index if enabled (Issue #108)
	if config.EnableDeduplication && config.UseRealS3 {
		index := manifest.NewFileDeduplicationIndex()
		index.SetChangeTime(statusChangeTime) // #2309 review: RecheckOriginal
		p.dedupIndex = index
		p.dedupEnabled = true
	}

	// Initialize local upload state if enabled (Issue #119: Enhanced resume).
	// #1011: it records the upload's settings so `cargoship resume` rebuilds the
	// same upload.
	if config.EnableLocalState && config.UseRealS3 {
		p.uploadState = localUploadState(config)
	}

	return p, nil
}

// localUploadState returns the local resume state this run saves (#119). A
// resumed run continues the one the upload saved (#1722), so the settings and
// start time recorded then are kept and the progress becomes this run's. It
// starts a new state when none is saved here (the upload was started on
// another host), and, with a warning, when the saved one can't be read or
// records another source or destination. A run that resumes nothing, the
// #1439 one under a resume ID with no saved progress in S3 included, starts a
// new state.
func localUploadState(config *PipelineConfig) *resume.UploadState {
	if !config.ResumeMode || config.ResumeUploadID == "" {
		return NewUploadState(config)
	}
	st, err := resume.LoadState(config.ResumeUploadID)
	switch {
	case err == nil && st.Bucket == config.S3Bucket && st.Prefix == config.S3Prefix &&
		sameSourcePath(st.SourceDir, config.SourcePath):
		keepRunProject(st, config)
		return st
	case err == nil:
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  The local resume state of upload %s records another source or destination, so "+
			"this run saves a new one\n", config.ResumeUploadID)
	case resume.StateExists(config.ResumeUploadID):
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Can't read the local resume state of upload %s (%v), so this run saves a new one\n",
			config.ResumeUploadID, err)
	}
	return NewUploadState(config)
}

// keepRunProject records config's project, with its tags, in st, the state
// a resumed run continues, when st records none (#1957 review round 3). A
// resume of such a state gates and records the upload under the run's
// --project (the CLI's resumeProject), but the state it saved still recorded
// none, so the next resume took its own --project, or none. A state with no
// settings, one saved before #1011, records none.
func keepRunProject(st *resume.UploadState, config *PipelineConfig) {
	if st.Settings == nil || st.Settings.ProjectID != "" || config.ProjectID == "" {
		return
	}
	st.Settings.ProjectID = config.ProjectID
	st.Settings.Tags = maps.Clone(config.Tags)
}

// closeTransporter ends the background goroutines of the run's transporter,
// if NewPipelineTransporter made it (#1991): its staging and adaptive
// transporters start them as they are built. The transporter still uploads
// after it, so a caller can run another pipeline with it. A transporter made
// any other way is the caller's to close, so it is left alone. Close's error
// is dropped: it can only say a background goroutine didn't stop cleanly,
// which doesn't touch the upload, and the context Close cancels ends them
// anyway.
func (p *Pipeline) closeTransporter() {
	if a, ok := p.config.Transporter.(*transporterAdapter); ok {
		_ = a.Close()
	}
}

// Run executes the pipeline
func (p *Pipeline) Run(ctx context.Context, rootPath string) (*Result, error) {
	// #2004: the sweep of a resumed upload leaves what S3 dates from here on.
	p.runStarted = time.Now()
	// #1991: a staging or adaptive transporter's background goroutines end
	// with the run, however it returns.
	defer p.closeTransporter()

	// #1435: a resume scans the source its upload records, whatever SourcePath
	// NewPipeline was given.
	if p.resumeSource != "" && !sameSourcePath(p.resumeSource, rootPath) {
		return nil, fmt.Errorf("refusing to resume upload %s: it is an upload of %s, not of %s",
			p.config.UploadID, p.resumeSource, filepath.ToSlash(rootPath))
	}
	// #1959 review round 1 (F2): and spelled as the upload records it.
	if root := resumeRoot(p.resumeSource, rootPath); root != rootPath {
		rootPath, p.config.SourcePath = root, root
	}
	if err := p.refuseNoStoredFiles(); err != nil {
		return nil, err
	}
	// #2273: the run reads its source through one handle on its root, the
	// caller's or one opened here, so a directory on the root's path, or
	// the root itself, swapped for a link during the run changes nothing it
	// reads: the scan's walk, and every open of a source file.
	srcRoot, releaseRoot, err := p.holdSourceRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer releaseRoot()

	// #1436: before the first write, since S3 overwrites without asking.
	if err := p.checkUploadIDUnused(ctx); err != nil {
		return nil, err
	}

	// Create root upload span if tracing enabled (Issue #155)
	var uploadSpan trace.Span
	if p.tracer != nil {
		tracer := p.tracer.(*tracing.PipelineTracer)
		ctx, uploadSpan = tracer.StartUploadSpan(ctx, p.config.UploadID)
		defer func() {
			if uploadSpan != nil {
				if result := recover(); result != nil {
					tracer.RecordError(uploadSpan, fmt.Errorf("panic: %v", result))
					uploadSpan.End()
					panic(result) // Re-panic after recording
				}
				uploadSpan.End()
			}
		}()
	}

	// Merge contexts
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Start progress tracking if enabled
	if p.config.EnableProgress {
		go p.trackProgress(ctx)
	}

	// Start partial manifest saving if enabled (Issue #157: Resume capability)
	// #1244: waitForCompletion halts both savers before it writes the outcome.
	defer p.haltSavers()
	if p.config.EnablePartialManifest && p.manifestBuilder != nil && p.config.UseRealS3 {
		p.saversWG.Add(1)
		go func() {
			defer p.saversWG.Done()
			p.savePartialManifestPeriodically(ctx)
		}()
	}

	// Start local state saving if enabled (Issue #119: Enhanced resume)
	if p.config.EnableLocalState && p.uploadState != nil {
		p.saversWG.Add(1)
		go func() {
			defer p.saversWG.Done()
			p.saveLocalStatePeriodically(ctx)
		}()
	}

	// Start all stages. #1732 review round 6: the run's record of its SMB
	// mounts, which the scan and the reads judge identities on, is this run's
	// alone: a later run (the next ghostship cycle) looks them up again.
	mounts := newSMBMounts()
	mounts.root = srcRoot // #2273
	// #2369: a resume re-reads what it would skip, where checksums were recorded.
	p.recheckStored(ctx, mounts)
	if err := p.startStages(ctx, rootPath, mounts); err != nil {
		if uploadSpan != nil && p.tracer != nil {
			tracer := p.tracer.(*tracing.PipelineTracer)
			tracer.RecordError(uploadSpan, err)
		}
		return nil, fmt.Errorf("failed to start stages: %w", err)
	}

	// Wait for completion
	result := p.waitForCompletion(ctx)

	// Copy uploaded keys to result (Issue #158)
	p.uploadedKeysMu.Lock()
	result.UploadedKeys = append([]string(nil), p.uploadedKeys...)
	result.UploadID = p.config.UploadID
	p.uploadedKeysMu.Unlock()
	result.DirectUpload = p.UsedDirectUpload()  // #1294
	result.StoredData = p.storedData()          // #2627
	result.SentUnanswered = p.sentUnconfirmed() // #2880 review, round 6

	// #1439: a run cancelled once its outcome was known is interrupted too, and
	// nothing is cleaned up on a cancelled context: every delete would fail,
	// and the resume state would be removed with the chunks still stored.
	if !result.Success && !result.Interrupted && ctx.Err() != nil {
		p.markInterrupted(ctx, result, fmt.Errorf("upload interrupted: %w", ctx.Err()))
	}

	// A scanner error is already in result (#999); it is also returned.
	// #1244: an interrupted run keeps what it stored for --resume, so neither
	// path cleans it up.
	// #1359: a cleanup that leaves objects behind is one of the run's errors, so
	// the upload's error says what is left; it used to be a warning line, and
	// was never reached, since cleanup counted the keys S3 refused as deleted.
	if scannerErr := p.scanner.Error(); scannerErr != nil {
		// Issue #158: Cleanup partial upload on failure
		if !result.Interrupted {
			err := p.cleanupPartialUpload(ctx)
			result.ResumeStateRemoved = p.resumeStateRemoved // #2880 review, round 6
			if err != nil {
				result.Errors = append(result.Errors, err)
				return result, errors.Join(scannerErr, err)
			}
			result.Cleaned = p.cleanedStored // #2880 review
		}

		return result, scannerErr
	}

	// Issue #158: Check if upload failed and cleanup if needed. #1436: not when
	// another upload holds the ID, whose objects share this run's keys.
	if !result.Success && !result.Interrupted && !p.uploadIDTaken {
		if err := p.cleanupPartialUpload(ctx); err != nil {
			result.Errors = append(result.Errors, err)
		}
		result.Cleaned = p.cleanedStored                 // #2880 review
		result.ResumeStateRemoved = p.resumeStateRemoved // #2880 review, round 6
	}

	// Record final span status (Issue #155)
	if uploadSpan != nil && p.tracer != nil {
		tracer := p.tracer.(*tracing.PipelineTracer)
		if result.Success {
			tracer.RecordSuccess(uploadSpan)
			tracer.AddFileAttributes(uploadSpan, "", result.TotalBytes, int(result.TotalFiles))
		} else if len(result.Errors) > 0 {
			tracer.RecordError(uploadSpan, result.Errors[0])
		}
	}

	return result, nil
}

// shouldUseDirectUpload determines if direct upload mode should be used based on workload characteristics
// Direct upload bypasses archiving/compression for better performance on small files
func (p *Pipeline) shouldUseDirectUpload(fileCount int64, totalSize int64) bool {
	// Force direct upload if explicitly requested (for testing/benchmarking)
	if p.config.ForceDirectUpload {
		return true
	}

	// Check if direct upload is explicitly enabled
	if p.config.EnableDirectUpload {
		return true
	}

	// Auto-detect if enabled
	if !p.config.EnableAutoDirectUpload {
		return false
	}

	// Don't use direct upload if no files
	if fileCount == 0 {
		return false
	}

	// #1798 review round 1: an incremental keeps the transfer mode of the
	// version it builds on, whatever the thresholds say of the tree now. A
	// negative file limit is RequireChunkedUpload's or DisableAutoDirectUpload's.
	if p.config.directKept && !p.config.EncryptManifest && p.config.DirectUploadMaxFiles >= 0 {
		return true
	}

	// Calculate average file size in MB
	avgFileSizeMB := float64(totalSize) / float64(fileCount) / (1024 * 1024)

	// Calculate total size in MB
	totalSizeMB := totalSize / (1024 * 1024)

	// Direct upload stores one S3 object per file — cheap and low-latency only for
	// a SMALL number of files. #466 measured (real S3, 5000 tiny files) that with
	// many files packing wins on every axis: it collapses thousands of PUTs into a
	// handful of chunk objects (~830× cheaper request cost) and turns a slow
	// serial-GET restore into a few chunk downloads, at ~5× the upload throughput.
	// So gate direct upload on a LOW file count — never route many files to it,
	// regardless of how small each one is. (A prior heuristic did the opposite,
	// forcing >1000 small files to direct.)
	underSizeThreshold := totalSizeMB < int64(p.config.DirectUploadThresholdMB)
	underFileCount := fileCount <= int64(p.config.DirectUploadMaxFiles)
	smallAvgSize := avgFileSizeMB < p.config.DirectUploadAvgSizeMB

	return underSizeThreshold && underFileCount && smallAvgSize
}

// applyDirectUploadDefaults fills in config's unset direct-upload thresholds
// (Issue #166) and turns the automatic choice on unless direct mode was asked
// for explicitly. NewPipeline applies them; so does PlanDirectUpload.
func applyDirectUploadDefaults(config *PipelineConfig) {
	if config.DirectUploadThresholdMB == 0 {
		config.DirectUploadThresholdMB = 500 // Default: 500MB max for direct upload
	}
	if config.DirectUploadMaxFiles == 0 {
		// #466: direct upload only pays off for a small number of files; beyond
		// this, packing is faster and far cheaper (measured on real S3). This is a
		// conservative cap — a measured crossover sweep can refine it later.
		config.DirectUploadMaxFiles = 1000
	}
	if config.DirectUploadAvgSizeMB == 0 {
		config.DirectUploadAvgSizeMB = 5.0 // Default: 5MB average file size threshold
	}
	if config.DirectUploadWorkers == 0 {
		config.DirectUploadWorkers = 256 // Default: 256 workers (matches s5cmd)
	}
	// EnableAutoDirectUpload defaults to true for automatic optimization
	if !config.EnableDirectUpload && !config.ForceDirectUpload {
		config.EnableAutoDirectUpload = true
	}
}

// transferChoice is how an upload stores its files, and the workload it was
// chosen for.
type transferChoice struct {
	direct    bool  // one object per file; false packs files into chunks
	fileCount int64 // the files and bytes the upload stores (workloadOf)
	totalSize int64
	walkErr   error // the walk failed, so the upload packs chunks
}

// chooseTransferMode is the transfer-mode choice for an upload of rootPath
// (Issue #166): direct mode when the workload qualifies (shouldUseDirectUpload)
// and direct mode can store every file (directModeFits), else chunks. Only a
// real-S3 upload goes direct. The error is one the upload fails with. Both
// startStages and PlanDirectUpload use it, so an estimate made before the
// upload counts the objects the upload stores (#1294). The workload is what
// the upload stores: an incremental run's change set, not the tree (#1628
// item 6).
func (p *Pipeline) chooseTransferMode(ctx context.Context, rootPath string) (transferChoice, error) {
	var c transferChoice
	if !p.config.UseRealS3 {
		return c, nil
	}
	c.fileCount, c.totalSize, c.walkErr = workloadOf(ctx, p.config, rootPath)
	if c.walkErr != nil {
		return c, nil
	}
	var err error
	c.direct, err = p.directForWorkload(rootPath, c.fileCount, c.totalSize)
	return c, err
}

// directForWorkload is chooseTransferMode's choice for rootPath's workload,
// fileCount files and totalSize bytes, as EstimateWorkload counts them.
func (p *Pipeline) directForWorkload(rootPath string, fileCount, totalSize int64) (bool, error) {
	if !p.shouldUseDirectUpload(fileCount, totalSize) {
		return false, nil
	}
	if totalSize > MaxSinglePutSize {
		return p.directModeFits(rootPath)
	}
	return true, nil
}

// ErrUploadCompleted is what a resume of an upload that already completed,
// its final manifest stored, returns as a *CompletedUploadError: NewPipeline,
// and the CLI's own check before it. A resumed run would overwrite its chunks
// and manifest (#904), and there is nothing to resume, so a command reports it
// and succeeds (#1786 review round 2). It was a refusal, exit 1.
var ErrUploadCompleted = errors.New("already completed — nothing to resume")

// CompletedUploadError is ErrUploadCompleted for one upload.
type CompletedUploadError struct {
	UploadID string
	// Bucket and Key are where the upload's final manifest is stored.
	Bucket, Key string
	// Note is what to say of the upload's local resume state (#1756): it is
	// marked completed now, or "" with none on this machine. MarkErr is set
	// instead when the state couldn't be marked, and names the files to
	// delete.
	Note    string
	MarkErr error
}

// Error says the upload is complete, and what was found of its state.
func (e *CompletedUploadError) Error() string {
	msg := fmt.Sprintf("upload %s %s (s3://%s/%s exists)", e.UploadID, ErrUploadCompleted, e.Bucket, e.Key)
	if e.MarkErr != nil {
		msg += "; " + e.MarkErr.Error()
	}
	return msg
}

// Unwrap returns ErrUploadCompleted.
func (e *CompletedUploadError) Unwrap() error { return ErrUploadCompleted }

// FoundCompleted is the CompletedUploadError of uploadID, whose final manifest
// is stored at s3://bucket/key, after marking the upload's local resume state
// completed (resume.MarkFoundCompleted, #1756): a run killed before it removed
// the state left it. A state already marked is said to be.
func FoundCompleted(uploadID, bucket, key string, marked bool) *CompletedUploadError {
	done := &CompletedUploadError{UploadID: uploadID, Bucket: bucket, Key: key}
	if marked {
		done.Note = "Its local resume state is marked completed, and `cargoship resume clean --completed` removes it"
		return done
	}
	done.Note, done.MarkErr = resume.MarkFoundCompleted(uploadID)
	return done
}

// refuseCompletedResume returns a *CompletedUploadError if uploadID already has
// a final manifest (#904). An error other than not-found also stops the resume,
// since it means the check could not rule out overwriting a completed upload,
// and marks nothing.
func refuseCompletedResume(ctx context.Context, client headObjectAPI, bucket, prefix, uploadID string) error {
	// #1012: every location a final manifest may have, current and legacy. The
	// keys were built from the prefix as given, so at a bucket root this checked
	// "/uploads/<id>/…" and missed a manifest at "uploads/<id>/…".
	for _, key := range manifest.ManifestObjectKeys(prefix, uploadID) {
		_, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err == nil {
			return FoundCompleted(uploadID, bucket, key, false)
		}
		if !isNoSuchKeyErr(err) {
			return fmt.Errorf("check whether upload %s already completed (s3://%s/%s; HeadObject on a missing key "+
				"returns 403 without s3:ListBucket): %w", uploadID, bucket, key, err)
		}
	}
	return nil
}

// isNoSuchKeyErr reports whether err is an S3 "object not found" (NoSuchKey /
// NotFound / 404). Used to treat a missing partial manifest as "no saved
// progress" during resume (#119) rather than a hard failure.
func isNoSuchKeyErr(err error) bool {
	var nsk *types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return true
		}
	}
	return false
}

// encryptedPartialKey returns the key of upload uploadID's encrypted partial
// manifest under bucket/prefix, at either key layout (#1012), as a HEAD finds
// it; "" when no HEAD finds one. A resume without the KMS settings refuses
// an upload that has one (#913, #2403 review item 1).
func encryptedPartialKey(ctx context.Context, client headObjectAPI, bucket, prefix, uploadID string) string {
	for _, base := range manifest.UploadsPrefixes(prefix) {
		key := base + uploadID + "/" + manifest.PartialEncryptedManifestFileNameGZ
		if _, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}); err == nil {
			return key
		}
	}
	return ""
}

// StrayEncryptedPartial is the refusal to resume upload uploadID, whose local
// resume state records that it was started without --encrypt-manifest, while
// an encrypted partial manifest is stored for it at key in bucket (#2403
// review round 2, item 2). Anyone who may write to the bucket can store one,
// and its resume then said the upload was started with --encrypt-manifest,
// and to resume it so, which was refused too. The resume is still refused,
// since which of the two is wrong can't be told from here.
func StrayEncryptedPartial(uploadID, bucket, key string) error {
	return fmt.Errorf("refusing to resume upload %s: its local resume state records that it was started without "+
		"--encrypt-manifest, and an encrypted partial manifest is stored for it, s3://%s/%s, so the two disagree. "+
		"Anyone who may write to the bucket can store that object: if the upload was started without "+
		"--encrypt-manifest, delete that object, and resume the upload again", uploadID, bucket, key)
}

// stateRecordsPlaintext reports whether this host's local resume state of the
// upload config resumes, of its source to its destination (as
// localUploadState takes it), records that it was started without
// --encrypt-manifest. Every state has recorded that since #119, before any
// partial manifest was encrypted (#913).
func stateRecordsPlaintext(config *PipelineConfig) bool {
	st, err := resume.LoadState(config.ResumeUploadID)
	return err == nil && st.Bucket == config.S3Bucket && st.Prefix == config.S3Prefix &&
		sameSourcePath(st.SourceDir, config.SourcePath) && !st.EncryptManifest
}

// buildScannerConfig derives the scanner stage config from the pipeline config.
// Extracted from startStages so the plumbing is unit-testable — in particular
// MagikaConfig (#30), which the scanner needs to run AI file-type detection and
// which was previously never set, so Magika never ran regardless of user config.
func buildScannerConfig(cfg *PipelineConfig, rootPath string) *ScannerConfig {
	return &ScannerConfig{
		RootPath:                   rootPath,
		Workers:                    cfg.ScannerWorkers,
		IncludeOnlyFiles:           cfg.IncludeOnlyFiles,              // Issue #148: Incremental sync file filtering
		ExcludePatterns:            cfg.ExcludePatterns,               // #710: operator exclusions from the signed config
		UseCompressedAwareChunking: cfg.EnableCompressedAwareChunking, // Phase 3.3
		ChunkTargetSizeMB:          cfg.ForceChunkSizeMB,              // Phase 3.3
		ChunkingConfig:             cfg.ChunkingConfig,                // Phase 5: Pass chunking config
		TierSelector:               cfg.TierSelector,                  // Issue #164: Tier-aware chunking
		TierChunkingStrategy:       cfg.TierChunkingStrategy,          // Issue #164: Tier chunking strategy
		MagikaConfig:               cfg.MagikaConfig,                  // Issue #30: AI file-type detection
	}
}

// probeSourceCase is how the source compares names (#2297,
// manifest.ProbeSourceFoldsCase): through the root the caller holds
// (PipelineConfig.SourceRoot), when it holds one (#2273 review), as a
// ghostship cycle reads its watch path through one handle, opened before
// its checks of the path; by the source's path otherwise.
func probeSourceCase(config *PipelineConfig) *bool {
	switch {
	case config.ProbeSourceCase != nil:
		return config.ProbeSourceCase(config.SourcePath)
	case config.SourceRoot != nil:
		return manifest.ProbeSourceFoldsCaseAt(config.SourceRoot)
	}
	return manifest.ProbeSourceFoldsCase(config.SourcePath)
}

// holdSourceRoot is the root the run reads rootPath through (#2273), and
// what releases it when the run is done: the caller's
// PipelineConfig.SourceRoot, which must be of rootPath and which the caller
// closes, or one opened here, which release closes. A caller's root must be
// a directory held open (sourcefs.Root.Held), or the run would read its
// source by its path (#2273 review, round 2).
func (p *Pipeline) holdSourceRoot(rootPath string) (root *sourcefs.Root, release func(), err error) {
	if r := p.config.SourceRoot; r != nil {
		if r.Path() != rootPath {
			return nil, nil, fmt.Errorf("refusing to run: the source root held open is %s, not %s, the root "+
				"the run was given", r.Path(), rootPath)
		}
		if !r.Held() {
			why := "it was no directory when it was opened"
			if err := r.Err(); err != nil {
				why = fmt.Sprintf("it couldn't be opened: %v", err)
			}
			return nil, nil, fmt.Errorf("refusing to run: the source root %s the run was given to read through "+
				"isn't a directory held open (%s), so the run would read its source by its path (#2273)", r.Path(), why)
		}
		return r, func() {}, nil
	}
	r := sourcefs.Open(rootPath)
	return r, func() { _ = r.Close() }, nil
}

// startStages builds and starts the run's stages, which read source files'
// identities on mounts, the run's record of its SMB mounts.
func (p *Pipeline) startStages(ctx context.Context, rootPath string, mounts *smbMounts) error {
	var err error
	p.scanRoot = rootPath // #1851: the root the scan's access records are relative to

	// Create scanner stage
	scannerConfig := buildScannerConfig(p.config, rootPath)
	scannerConfig.mounts = mounts
	p.scanner, err = NewScannerStage(scannerConfig, p.chunkChan, p) // Pass pipeline reference for manifest tracking
	if err != nil {
		return fmt.Errorf("failed to create scanner: %w", err)
	}
	p.scanner.visited = p.scanVisited // #1741: nil but in tests
	// #2297 review: the probe answers for the root, and a merge applies the
	// answer to every path of the version. A directory below that holds two
	// names equal but for case keeps case, and a merge that folded them took
	// them for a type change, so the scan records that the source keeps case.
	// Round 2: so does one that holds two names verify folds alike.
	if mb, ok := p.manifestBuilder.(*manifest.Builder); ok && mb.SourceFoldsCase() {
		p.scanner.casePairs = &manifest.CasePairs{}
		p.scanner.keepsCase = func() {
			keeps := false
			mb.SetSourceFoldsCase(&keeps)
		}
	}
	if p.resumeIdx != nil {
		// #904: number this run's chunks above every stored one, so a re-uploaded
		// chunk's key can't overwrite a stored chunk that other entries still use.
		p.scanner.chunkIDSeq.Store(int64(p.resumeIdx.nextChunkID))
	}

	// Issue #166: Check if we should use direct upload (fast path for small files)
	// Only check when using real S3 (not simulation mode)
	choice, err := p.chooseTransferMode(ctx, rootPath)
	if err != nil {
		return err
	}
	if choice.walkErr != nil {
		// Log warning but continue with standard path
		_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: Failed to estimate workload, using standard upload path: %v\n", choice.walkErr)
	} else if choice.fileCount > 0 {
		// #1438: the resume state's totals until the scan has its exact count.
		p.setScanTotals(choice.fileCount, choice.totalSize)
	}
	useDirectUpload := choice.direct
	// #2312 review round 4: before the run stores anything.
	if err := p.refuseOverLegacy(ctx, rootPath, useDirectUpload); err != nil {
		return err
	}
	if useDirectUpload {
		avgSizeMB := float64(choice.totalSize) / float64(choice.fileCount) / (1024 * 1024)
		p.infof("📦 Using direct upload mode (fast path): %d files, %.2f MB total, %.2f MB avg\n",
			choice.fileCount, float64(choice.totalSize)/(1024*1024), avgSizeMB)
	}

	// #1282: record the mode, so a resume keeps it rather than choosing again.
	if p.config.UseRealS3 {
		p.recordTransferMode(useDirectUpload)
	}

	// Issue #166: Direct upload path (bypasses archiving/compression for small files)
	if useDirectUpload {
		// Build manifest builder reference if available
		var directManifest directManifestBuilder
		if mb, ok := p.manifestBuilder.(directManifestBuilder); ok {
			directManifest = mb
		}

		// Create direct uploader stage
		directConfig := &DirectUploaderConfig{
			S3Client:        p.config.S3Client.(S3Uploader),
			Bucket:          p.config.S3Bucket,
			Prefix:          p.config.S3Prefix,
			UploadID:        p.config.UploadID,   // #591: isolate direct objects under uploads/<id>/
			SourcePath:      p.config.SourcePath, // #480: keys preserve directory structure
			mounts:          mounts,
			FileChecksums:   p.config.FileChecksums, // CSH-SEC-002: per-file SHA-256 in direct mode too
			Workers:         p.config.DirectUploadWorkers,
			MaxRetries:      3,
			RetryDelay:      time.Second,
			ManifestBuilder: directManifest,
			// #946: the KMS key and storage class apply to direct objects too.
			SSEKMSKeyID:  p.config.dataKMSKeyID(),
			StorageClass: types.StorageClass(p.config.S3StorageClass),
			TierSelector: p.config.TierSelector, // #1014: --auto-tier picks per file
			TagChunks:    p.config.TagChunks,    // #1077: opt-in lifecycle tag
			OnFileStored: p.markFirstStored,     // #1318: first resume-state save on the first file
		}
		if p.resumeIdx != nil {
			// #1318: skip the files the interrupted run stored, as the chunked
			// path skips its stored chunks (#904), once a listing shows each
			// one still stored (#2201, #2270). #2270 review: a client that
			// can HEAD and not list checks each file with a HEAD, as before.
			client, _ := p.config.S3Client.(headObjectAPI)
			directConfig.Stored = func(ctx context.Context, f chunking.File, key string) (bool, error) {
				return p.directFileStored(ctx, f, key, client, p.config.S3Bucket)
			}
			directConfig.StoredClass = p.storedFileClass // #1497
		}

		p.directUploader, err = NewDirectUploaderStage(directConfig, p.chunkChan, p.resultChan)
		if err != nil {
			return fmt.Errorf("failed to create direct uploader: %w", err)
		}

		// Start scanner and direct uploader
		if err := p.scanner.Start(ctx); err != nil {
			return fmt.Errorf("failed to start scanner: %w", err)
		}

		if err := p.directUploader.Start(ctx); err != nil {
			return fmt.Errorf("failed to start direct uploader: %w", err)
		}

		// Direct upload mode - skip archiver and standard uploader creation
		return nil
	}

	// Standard upload path: archiver + uploader
	// Create archiver stage based on configuration
	archiverConfig := &ArchiverConfig{
		Workers:         p.config.ArchiverWorkers,
		SourcePath:      p.config.SourcePath, // CSH-SEC-001: confine source reads to the scan root
		mounts:          mounts,
		CompressionType: "zstd",
		BufferSize:      64 * 1024, // 64KB
		UploadID:        p.config.UploadID,
		ShardCount:      p.config.ShardCount,
		// #316: honor --compression-level and --shard-strategy. Both were
		// accepted by the CLI and dropped here before this was wired.
		CompressionLevel: p.config.CompressionLevel,
		ShardStrategy:    p.config.ShardStrategy,
		// Phase 3.3: Archive padding configuration
		EnablePadding:        p.config.EnableArchivePadding,
		MaxPaddingRatio:      p.config.MaxPaddingRatio,
		UseLowEntropyPadding: true, // S3-optimized zero-byte padding
		// #271: per-file content checksums (on by default; see PipelineConfig).
		FileChecksums: p.config.FileChecksums,
		// #436: random-access frame index size (0 = single frame per chunk).
		FrameSize: p.config.FrameSize,
	}

	// Create uploader stage (real S3 or simulated)
	if p.config.UseRealS3 {
		// Use real AWS S3 uploader
		if p.config.S3Client == nil {
			return fmt.Errorf("S3Client required when UseRealS3 is true")
		}

		// Phase 3.2: Direct archiver-to-uploader with built-in sharding (NO ROUTER)
		if p.config.EnableMultiPrefix && p.config.EnableArchiverSharding {
			// Create per-prefix channels for archiver to write to directly
			p.prefixChans = make(map[string]chan *Job)
			for i := 0; i < p.config.ShardCount; i++ {
				shardName := fmt.Sprintf("shard-%d", i)
				p.prefixChans[shardName] = make(chan *Job, p.config.ArchiveBufferSize/p.config.ShardCount)
			}

			// Create write-only map for archiver, read-only map for uploader
			archiverOutputs := make(map[string]chan<- *Job)
			uploaderInputs := make(map[string]<-chan *Job)
			for name, ch := range p.prefixChans {
				archiverOutputs[name] = ch
				uploaderInputs[name] = ch
			}

			// Create archiver with built-in sharding (NO p.archiveChan!)
			p.archiver, err = NewArchiverStageWithSharding(archiverConfig, p.chunkChan, archiverOutputs, p.config.ShardCount)
			if err != nil {
				return fmt.Errorf("failed to create archiver: %w", err)
			}

			// Create S3MultiPrefixUploader (same as Phase 3.1)
			s3Config := &S3UploaderConfig{
				PartSize:     p.config.S3PartSize,
				MaxRetries:   3,
				RetryDelay:   time.Second,
				S3Client:     p.config.S3Client.(*s3.Client),
				Bucket:       p.config.S3Bucket,
				Prefix:       p.config.S3Prefix,
				StorageClass: types.StorageClass(p.config.S3StorageClass),
				// #946: SSE-KMS under the configured key on the SDK path, which
				// writes every chunk when no transporter is set (and on resume).
				ServerSideEncryption: p.config.dataSSE(),
				SSEKMSKeyId:          p.config.dataKMSKeyID(),
				TierSelector:         p.config.TierSelector,
				TagChunks:            p.config.TagChunks, // #1077: opt-in lifecycle tag
				// #424: real congestion control on the multi-prefix upload path.
				EnableOptimization: p.config.EnableOptimization,
				CongestionControl:  p.config.CongestionControl,
			}

			if p.config.S3PartSize == 0 {
				s3Config.PartSize = 64 * 1024 * 1024
			}

			// v0.6.2: Add transporter if configured
			if p.config.Transporter != nil {
				if transporter, ok := p.config.Transporter.(s3transport.BasicTransporter); ok {
					s3Config.Transporter = transporter
				}
			}

			p.multiPrefixUploader, err = NewS3MultiPrefixUploaderStage(
				s3Config,
				uploaderInputs,
				p.resultChan,
				p.config.WorkersPerPrefix,
				p,   // Pass pipeline reference for manifest tracking
				nil, // Use default logger
			)
			if err != nil {
				return fmt.Errorf("failed to create multi-prefix S3 uploader: %w", err)
			}

			// NO ROUTER CREATED - archiver shards directly! ✅

		} else if p.config.EnableMultiPrefix {
			// Phase 3.1: Multi-prefix with router (original implementation)

			// Create archiver with single output (Phase 3.1 uses router)
			p.archiver, err = NewArchiverStage(archiverConfig, p.chunkChan, p.archiveChan)
			if err != nil {
				return fmt.Errorf("failed to create archiver: %w", err)
			}

			// Create per-prefix channels for parallel uploads
			p.prefixChans = make(map[string]chan *Job)
			for i := 0; i < p.config.ShardCount; i++ {
				shardName := fmt.Sprintf("shard-%d", i)
				// Buffered channels to allow some queueing per prefix
				p.prefixChans[shardName] = make(chan *Job, p.config.ArchiveBufferSize/p.config.ShardCount)
			}

			// Create directional channel maps for router (write-only) and uploader (read-only)
			routerOutputs := make(map[string]chan<- *Job)
			uploaderInputs := make(map[string]<-chan *Job)
			for name, ch := range p.prefixChans {
				routerOutputs[name] = ch  // Write-only for router
				uploaderInputs[name] = ch // Read-only for uploader
			}

			// Create PrefixRouter to distribute jobs to per-prefix channels
			p.router = NewPrefixRouter(p.archiveChan, routerOutputs)

			// Create S3MultiPrefixUploader with per-prefix worker pools
			s3Config := &S3UploaderConfig{
				PartSize:     p.config.S3PartSize,
				MaxRetries:   3,
				RetryDelay:   time.Second,
				S3Client:     p.config.S3Client.(*s3.Client),
				Bucket:       p.config.S3Bucket,
				Prefix:       p.config.S3Prefix,
				StorageClass: types.StorageClass(p.config.S3StorageClass),
				// #946: SSE-KMS under the configured key on the SDK path, which
				// writes every chunk when no transporter is set (and on resume).
				ServerSideEncryption: p.config.dataSSE(),
				SSEKMSKeyId:          p.config.dataKMSKeyID(),
				TierSelector:         p.config.TierSelector,
				TagChunks:            p.config.TagChunks, // #1077: opt-in lifecycle tag
				// #424: real congestion control on the multi-prefix upload path.
				EnableOptimization: p.config.EnableOptimization,
				CongestionControl:  p.config.CongestionControl,
			}

			if p.config.S3PartSize == 0 {
				s3Config.PartSize = 64 * 1024 * 1024 // 64MB default
			}

			// v0.6.2: Add transporter if configured
			if p.config.Transporter != nil {
				if transporter, ok := p.config.Transporter.(s3transport.BasicTransporter); ok {
					s3Config.Transporter = transporter
				}
			}

			p.multiPrefixUploader, err = NewS3MultiPrefixUploaderStage(
				s3Config,
				uploaderInputs,
				p.resultChan,
				p.config.WorkersPerPrefix,
				p,   // Pass pipeline reference for manifest tracking
				nil, // Use default logger
			)
			if err != nil {
				return fmt.Errorf("failed to create multi-prefix S3 uploader: %w", err)
			}
		} else {
			// Phase 2: Single-prefix legacy uploader

			// Create archiver with single output (Phase 2)
			p.archiver, err = NewArchiverStage(archiverConfig, p.chunkChan, p.archiveChan)
			if err != nil {
				return fmt.Errorf("failed to create archiver: %w", err)
			}

			s3Config := &S3UploaderConfig{
				Workers:      p.config.UploaderWorkers,
				PartSize:     p.config.S3PartSize,
				MaxRetries:   3,
				RetryDelay:   time.Second,
				S3Client:     p.config.S3Client.(*s3.Client),
				Bucket:       p.config.S3Bucket,
				Prefix:       p.config.S3Prefix,
				StorageClass: types.StorageClass(p.config.S3StorageClass),
				// #946: SSE-KMS under the configured key on the SDK path, which
				// writes every chunk when no transporter is set (and on resume).
				ServerSideEncryption: p.config.dataSSE(),
				SSEKMSKeyId:          p.config.dataKMSKeyID(),
				TierSelector:         p.config.TierSelector,
				TagChunks:            p.config.TagChunks, // #1077: opt-in lifecycle tag
				// #424: real congestion control on the multi-prefix upload path.
				EnableOptimization: p.config.EnableOptimization,
				CongestionControl:  p.config.CongestionControl,
			}

			if p.config.S3PartSize == 0 {
				s3Config.PartSize = 64 * 1024 * 1024 // 64MB default
			}

			// v0.6.2: Add transporter if configured
			if p.config.Transporter != nil {
				if transporter, ok := p.config.Transporter.(s3transport.BasicTransporter); ok {
					s3Config.Transporter = transporter
				}
			}

			p.s3Uploader, err = NewS3UploaderStage(s3Config, p.archiveChan, p.resultChan, p, nil)
			if err != nil {
				return fmt.Errorf("failed to create S3 uploader: %w", err)
			}
		}
	} else {
		// Use simulated uploader for testing

		// Create archiver with single output (simulated uploader mode)
		p.archiver, err = NewArchiverStage(archiverConfig, p.chunkChan, p.archiveChan)
		if err != nil {
			return fmt.Errorf("failed to create archiver: %w", err)
		}

		uploaderConfig := &UploaderConfig{
			Workers:     p.config.UploaderWorkers,
			PartSize:    5 * 1024 * 1024, // 5MB parts
			Concurrency: 4,
			MaxRetries:  3,
			RetryDelay:  time.Second,
		}
		p.uploader, err = NewUploaderStage(uploaderConfig, p.archiveChan, p.resultChan)
		if err != nil {
			return fmt.Errorf("failed to create uploader: %w", err)
		}
	}

	p.archiver.readHook = p.archiveReadHook // nil but in tests

	// Start all stages
	if err := p.scanner.Start(ctx); err != nil {
		return fmt.Errorf("failed to start scanner: %w", err)
	}

	if err := p.archiver.Start(ctx); err != nil {
		return fmt.Errorf("failed to start archiver: %w", err)
	}

	// Start the appropriate uploader
	if p.config.UseRealS3 {
		if p.config.EnableMultiPrefix {
			// Phase 3.2: Direct archiver sharding (NO ROUTER)
			if p.config.EnableArchiverSharding {
				// Only start multi-prefix uploader (router skipped)
				if err := p.multiPrefixUploader.Start(ctx); err != nil {
					return fmt.Errorf("failed to start multi-prefix S3 uploader: %w", err)
				}
			} else {
				// Phase 3.1: Start PrefixRouter and MultiPrefixUploader
				if err := p.router.Start(ctx); err != nil {
					return fmt.Errorf("failed to start prefix router: %w", err)
				}

				if err := p.multiPrefixUploader.Start(ctx); err != nil {
					return fmt.Errorf("failed to start multi-prefix S3 uploader: %w", err)
				}
			}
		} else {
			// Phase 2: Single-prefix uploader
			if err := p.s3Uploader.Start(ctx); err != nil {
				return fmt.Errorf("failed to start S3 uploader: %w", err)
			}
		}
	} else {
		if err := p.uploader.Start(ctx); err != nil {
			return fmt.Errorf("failed to start uploader: %w", err)
		}
	}

	return nil
}

// waitForCompletion waits for all stages to complete and collects results
func (p *Pipeline) waitForCompletion(ctx context.Context) *Result {
	result := &Result{
		Started: p.runStarted, // #3011
		Success: true,
	}

	// Wait for results
	for job := range p.resultChan {
		// #1766: the files the job's stage left out, which the manifest won't
		// list. Not of a chunk a resumed run skipped as stored: its archive
		// was ended unread, and the stored chunk holds the files.
		var left []SkippedFile
		if !job.Skipped {
			left = job.SkippedFiles()
			result.SkippedFiles = append(result.SkippedFiles, left...)
		}
		// #1766: a chunk whose every file was left out stored nothing. It is
		// no chunk, and no failure: its files are left out like any other.
		none := !job.Skipped && job.storedNothing()
		if none {
			job.Error = nil
		}
		// #447: a chunk skipped on resume (already uploaded) must not be counted
		// as uploaded. TotalChunks is the sum of both.
		switch {
		case job.Skipped:
			result.ChunksSkipped++
			result.TotalChunks++
		case !none:
			result.ChunksUploaded++
			result.TotalChunks++
		}

		if job.Error != nil {
			result.Success = false
			result.Errors = append(result.Errors, job.Error)
			result.FailedJobs = append(result.FailedJobs, job) // Issue #103: Track failed jobs
			p.mu.Lock()
			p.errors = append(p.errors, job.Error)
			p.mu.Unlock()
		}

		// Update progress
		p.progress.mu.Lock()
		p.progress.progress.ChunksCompleted++
		p.progress.progress.BytesProcessed += job.ArchiveSize.Load()
		// #1766: but the files left out.
		p.progress.progress.FilesProcessed += int64(job.Chunk.FileCount - len(left))
		if job.Error == nil {
			// #1438: the resume state's completed counts, of stored chunks only.
			// #1820: in the scan's bytes, as the state's TotalBytes is, not the
			// bytes archived: a resume budgets TotalBytes - CompletedBytes as
			// what is left to upload, and a file that grew after the scan would
			// take that below what the chunks not stored hold. #1766: a file
			// left out isn't stored.
			p.progress.progress.StoredFiles += int64(job.Chunk.FileCount - len(left))
			p.progress.progress.StoredBytes += job.Chunk.TotalSize - job.skippedScanBytes()
		}
		p.progress.mu.Unlock()

		if job.Error == nil && !none {
			result.addStoredByClass(job) // #1497
			result.addSmallByClass(job)  // #2198
			// #1851: before the first save, which drops their access records.
			p.noteStored(job)
			// #1244: the uploader recorded it before sending the job on. After
			// the counts above, so the first state save includes this chunk.
			p.markFirstStored()
		}
	}

	// Get final progress
	p.progress.mu.RLock()
	result.Progress = p.progress.progress
	result.TotalFiles = p.progress.progress.FilesProcessed
	result.TotalBytes = p.progress.progress.BytesProcessed
	result.ChunksCreated = p.progress.progress.ChunksCompleted
	p.progress.mu.RUnlock()

	result.TotalTime = time.Since(result.Progress.StartTime)
	// #1766: with the copies of those left out, which the dedup index found.
	result.SkippedFiles = append(result.SkippedFiles, p.skippedCopies(result.SkippedFiles)...)
	slices.SortFunc(result.SkippedFiles, func(a, b SkippedFile) int { return strings.Compare(a.Path, b.Path) })
	p.skipped = result.SkippedFiles

	// #1244: every chunk is in; no periodic save may land after the outcome below.
	p.haltSavers()

	// #1244: the caller cancelled the run (SIGINT or SIGTERM in the CLI). The
	// uploaders drop their queued jobs on cancellation without reporting them, so
	// a run whose scan had finished still looked successful here, and only the
	// cancelled context stopped the final manifest from being written over the
	// missing files. An interrupted run writes no final manifest, keeps what it
	// stored, and saves the state that records it.
	if ctx.Err() != nil {
		p.markInterrupted(ctx, result, fmt.Errorf("upload interrupted: %w", ctx.Err()))
		return result
	}

	// #999: a failed scan fails the run just as a failed chunk does, and it must do
	// so here, before the manifest decision below. The scanner error used to be
	// checked only after this function had written the final manifest, which then
	// listed just the files scanned before the error. Run's cleanup deleted the
	// chunks under it, the next sync diffed the scanned files as unchanged, and
	// resume refused the upload as complete.
	scanErr := p.scanError()
	if scanErr != nil {
		result.Success = false
		result.Errors = append(result.Errors, scanErr)
		p.mu.Lock()
		p.errors = append(p.errors, scanErr)
		p.mu.Unlock()
	}
	// #1239: a scan that found nothing it can store sent nothing, so there is no
	// resume state to keep and no "upload incomplete" to report.
	var nothing *manifest.NothingToUploadError
	if errors.As(scanErr, &nothing) {
		return result
	}

	// Step 5: Upload manifest to S3 after all chunks complete (Issue #97)
	//
	// A manifest failure FAILS THE CYCLE (#704). It was previously a printed warning that
	// left Success true, which was a data-protection hole rather than a cosmetic one:
	// runOneSync caches the effective manifest on success, so the cache recorded a dataset
	// whose manifest never reached S3. Every later cycle then reported "no changes" while
	// the chunks already uploaded had no manifest — unreachable to restore and verify,
	// billed, and never retried. Seen on a real NAS as 23 chunk objects present,
	// manifest.json.gz a 404, and 26 GB left unprotected behind a healthy heartbeat.
	//
	// The chunks are worthless without the manifest, so there is no partial success to
	// report here. Failing makes the next cycle re-upload, which is the recoverable
	// outcome.
	//
	// The final manifest is written ONLY when every chunk succeeded (#902) and the scan
	// completed (#999, folded in above). It used to be
	// written regardless: a failed chunk's files went into it with an empty S3Key, and
	// uploadManifest then deleted the partial manifest and the local resume state. The
	// next sync's delta saw those files as unchanged, so they were never uploaded, and
	// --resume had nothing left to resume from. In a version chain the bad entry also
	// shadowed the previous version's good one. With no final manifest the next run
	// treats the whole dataset as not yet stored, and resume keeps its state.
	// #1766: a run that left out more of its files than its cap allows fails
	// before its manifest, as a run that couldn't read them did.
	p.capSkipped(result)
	if p.manifestBuilder != nil && p.config.UseRealS3 && !result.Success {
		p.keepResumeState(ctx, false)
	}
	if p.manifestBuilder != nil && p.config.UseRealS3 && result.Success {
		sent := p.writeFinalManifest(ctx, result)
		if result.Success {
			p.manifestMu.Lock()
			p.storedManifest = sent
			p.manifestMu.Unlock()
		}
		p.addUndeleted(result)                        // #1959
		result.Swept = p.swept                        // #2004
		result.LegacyKept = p.legacyKept              // #2312
		result.ReplacedDeleted = p.replacedDeleted    // #2049
		result.ReplacedSmallByClass = p.replacedSmall // #2275
	}

	return result
}

// writeFinalManifest writes the final manifest of a run that succeeded,
// and settles a write that failed by what is stored at its key
// (manifestWriteFailed), which may fail the run. It returns the object the
// write sent.
func (p *Pipeline) writeFinalManifest(ctx context.Context, result *Result) manifest.SentObject {
	var sent manifest.SentObject
	var attempts WriteAttempts // #3136: how S3 answered each attempt of the write
	if err := p.uploadManifest(ctx, &sent, &attempts); err != nil {
		p.manifestWriteFailed(ctx, result, &sent, attempts.RefusedEach(sent.Bucket, sent.Key), err)
	} else if stamp, ok := sent.Stamp(); ok {
		result.ManifestStamp = &stamp // #1830
	}
	return sent
}

// scanError waits for the scanner goroutine to exit and returns its error. The
// result channel closes once the scanner has closed its output, which can be just
// before the goroutine records the error, so reading Error() without the wait could
// miss it (#999).
func (p *Pipeline) scanError() error {
	if p.scanner == nil {
		return nil
	}
	p.scanner.wg.Wait()
	return p.scanner.Error()
}

// uploadManifest finalizes and uploads the manifest to S3. It records in sent
// the object it sends, so a failed write can be read back (#1622), and in
// attempts each request the write sends (#3136).
func (p *Pipeline) uploadManifest(ctx context.Context, sent *manifest.SentObject, attempts *WriteAttempts) error {
	builder := p.manifestBuilder.(*manifest.Builder)

	// Issue #108: Export deduplication metadata if enabled
	if p.dedupEnabled && p.dedupIndex != nil {
		dedupIndex := p.dedupIndex.(*manifest.FileDeduplicationIndex)
		// #481: duplicate FileEntries were recorded at scan time with a placeholder
		// empty S3Key; fill in each one's real location (from its content's first
		// occurrence, now uploaded) so duplicates are restorable.
		builder.PatchDuplicateLocations(dedupIndex)
		builder.SetDeduplication(dedupIndex.ExportToManifest())
	}

	// Issue #185: Embed DVC pipeline and Git metadata when provided.
	if p.config.DVCPipelineData != nil {
		builder.SetDVCPipeline(p.config.DVCPipelineData)
	}
	if p.config.GitMetadataData != nil {
		builder.SetGitMetadata(p.config.GitMetadataData)
	}

	// Finalize the manifest
	p.manifestMu.Lock()
	manifestData := builder.Finalize()
	// #1959: a file the interrupted run stored that this resume's scan didn't
	// find is one the source no longer has. A resume that succeeds stores
	// what an uninterrupted run of the source would: the version leaves the
	// file out, or records it deleted for a sync that tracks deletes.
	var dropped []manifest.FileEntry
	if p.resumeIdx != nil {
		manifestData, dropped = manifestData.WithoutEntries(builder.Unscanned())
		manifestData = manifestData.WithTombstones(dropped)
		noteDropped(termsafe.Stderr(), manifestData, dropped)
	}
	// #1766: nor does it list a file the run left out: no object it names
	// holds the file's bytes, or holds bytes read while the file changed. No
	// tombstone either: a sync's version before it keeps its copy, and the
	// next run's scan finds the file as it is then.
	manifestData, _ = manifestData.WithoutEntries(skippedEntryKeys(p.skipped))
	// #2309 review: its deduplication record counts the copies it lists, and
	// records the originals it lists as stored as they were hashed.
	var dedupMetadata *manifest.ManifestDeduplication
	if dedupIndex, ok := p.dedupIndex.(*manifest.FileDeduplicationIndex); ok && p.dedupEnabled && manifestData.Deduplication != nil {
		listed := *manifestData
		listed.Deduplication = dedupIndex.ExportListed(manifestData.Files)
		manifestData, dedupMetadata = &listed, listed.Deduplication
	}
	// #1440: a stored chunk this resume uploaded again holds no file the
	// manifest restores. The builder keeps it, so a partial manifest saved if
	// this write fails still records it for the next resume. #1959: nor does
	// one whose files the source no longer has, or a direct file's object.
	manifestData, p.replacedChunks = manifestData.WithoutUnboundChunks(p.resumeIdx.storedChunkKeys())
	// #2310: nor the object of a direct file the interrupted run stored that
	// this run recorded as a copy of another (Builder.ReplaceFile).
	copies := builder.Replaced()
	p.replacedFiles = p.replacedDirectFiles(manifestData, append(slices.Clone(dropped), copies...))
	p.replacedCopies = make(map[string]bool, len(copies))
	for _, f := range copies {
		p.replacedCopies[f.S3Key] = true
	}
	p.finalManifest = manifestData // expose via GetManifest()
	p.manifestMu.Unlock()
	if dedupMetadata != nil && dedupMetadata.DuplicateFiles > 0 {
		p.infof("📊 Deduplication: %d/%d files were duplicates (%.1f%% space saved, %.2f MB saved)\n",
			dedupMetadata.DuplicateFiles,
			dedupMetadata.UniqueFiles+dedupMetadata.DuplicateFiles,
			dedupMetadata.DeduplicationPct,
			float64(dedupMetadata.BytesSaved)/(1024*1024))
	}

	// Get S3 client
	s3Client := attempts.Client(p.config.S3Client.(*s3.Client))

	// Check if manifest encryption is enabled (Issue #163)
	//
	// #913: an --encrypt-manifest upload that can't be encrypted fails. It used to
	// fall through to a plaintext upload whenever the KMS client or key was
	// missing, and UploadToS3WithEncryption also went plaintext when the manifest
	// had lost its Encryption block, as every resumed upload's had.
	// #1300: --quiet drops the "Manifest uploaded" lines below as well. #1254
	// kept them for dvc-cargoship before v0.47.0, which read the upload ID from
	// them; the plugin reads `upload --json` since #1295, and so should scripts.
	if p.config.EncryptManifest {
		kmsClient, err := p.manifestKMS()
		if err != nil {
			return err
		}
		if manifestData.Encryption == nil {
			manifestData.Encryption = &manifest.EncryptionMetadata{Enabled: true}
		}
		manifestData.Encryption.ManifestEncrypted = true
		manifestData.Encryption.ManifestKMSKeyID = p.config.KMSKeyID

		// Upload with encryption
		// The write's error is returned as it is: manifestWriteFailed wraps it.
		err = manifestData.UploadToS3WithEncryption(ctx, s3Client, kmsClient, true, manifest.CreateOnly(), manifest.RecordSent(sent))
		if err != nil {
			return err
		}

		p.infof("✅ Encrypted manifest uploaded: s3://%s/%s (%d files, %d chunks)\n", p.config.S3Bucket,
			manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, manifest.EncryptedManifestFileNameGZ), len(manifestData.Files), len(manifestData.Chunks))
	} else {
		// Regular upload without encryption
		err := manifestData.UploadToS3(ctx, s3Client, true, manifest.CreateOnly(), manifest.RecordSent(sent))
		if err != nil {
			return err
		}

		p.infof("✅ Manifest uploaded: s3://%s/%s (%d files, %d chunks)\n", p.config.S3Bucket,
			manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, manifest.ManifestFileNameGZ), len(manifestData.Files), len(manifestData.Chunks))
	}

	p.finishManifestWrite(ctx)
	return nil
}

// finishManifestWrite removes the resume state of an upload whose final
// manifest is stored: the partial manifest (#157) and the local state (#119).
// #1439: on a bounded context of its own, so a signal that lands after the
// write can't leave the partial manifest behind. #2381 review round 3: and
// each delete after it on one of its own (afterSave), as deleteReplaced can
// read the other manifests under the prefix again first (keptReplaced),
// which in a dataset of a thousand outran the 30 s: it kept every object it
// left out, and deleteSkippedObjects ran on a dead context after it.
// deleteReplaced takes ctx, and bounds its steps itself: its read, unlike
// its lookups and deletes, a signal ends (#2417 review).
func (p *Pipeline) finishManifestWrite(ctx context.Context) {
	afterSave(ctx, p.deletePartialManifest)
	p.deleteLocalState()
	p.deleteReplaced(ctx)
	afterSave(ctx, p.deleteSkippedObjects) // #1766
	// #2004: then what a stopped run left that no manifest names. On a bound
	// of its own, which a signal cuts short: the manifest is stored.
	sctx, scancel := context.WithTimeout(ctx, sweepTimeout)
	defer scancel()
	p.sweepResumed(sctx, p.GetManifest())
}

// afterSave runs f on a context of its own, bounded by interruptSaveTimeout,
// which a signal on ctx doesn't end (#1439).
func afterSave(ctx context.Context, f func(context.Context)) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptSaveTimeout)
	defer cancel()
	f(c)
}

// storedChunkKeys returns the keys of the chunks the interrupted upload had
// stored, or nil when ix is nil (not a resume).
func (ix *resumeIndex) storedChunkKeys() map[string]bool {
	if ix == nil || len(ix.chunks) == 0 {
		return nil
	}
	keys := make(map[string]bool, len(ix.chunks))
	for k := range ix.chunks {
		keys[k] = true
	}
	return keys
}

// deleteReplaced deletes the stored objects this resume left out of the final
// manifest: the chunks whose files it uploaded again (#1440), or which hold
// only files the source no longer has, and the objects of such direct files
// (#1959). It runs once the final manifest is stored, when nothing can still
// point at them: before that, a partial manifest saved earlier in the run
// still did. Each object it can't delete, or whose delete S3's answer doesn't
// confirm (#2061), is said on stderr, since no manifest lists it and it may
// still be billed, and counted in the run's result (Undeleted), so the budget
// ledger records it. #1959: it was said on stdout, and not counted.
//
// #2004: a ghostship cycle's resume deletes none of them, as its sweep
// deletes nothing: the writer's role can't, by design, so each resume warned
// of each object. The sweep's one line names them, and counts them
// (reportUnnamed).
//
// #2049: what it deletes is counted, by the class each object was in, in
// Result.ReplacedDeleted, so the budget books the early deletion of one
// deleted from a class with a minimum storage duration, as `cargoship
// delete` and the sweep do. Its class is the one S3 holds it in, read before
// the delete with a HEAD of its own key, on a bound of its own, with or
// without --auto-tier (replacedClasses, review M1 and round 2). One S3
// doesn't hold is still sent the delete, and is booked as neither deleted
// nor left.
//
// #2113: it deletes only the upload's own objects (ownReplaced). It deleted
// each at the key the partial manifest gave it, so an entry naming another
// upload's file, or the upload's own manifest, had that deleted. Any other is
// kept and said, and counted as neither.
func (p *Pipeline) deleteReplaced(ctx context.Context) {
	if len(p.replacedChunks)+len(p.replacedFiles) == 0 || !p.config.UseRealS3 {
		return
	}
	if _, sweeps := p.sweepClient(p.GetManifest()); sweeps && p.config.SyncCycle == resume.CycleGhostship {
		return
	}
	client, ok := p.config.S3Client.(*s3.Client)
	if !ok || client == nil {
		return
	}
	// #1439: its lookups and its deletes each on a bound of its own, which a
	// signal on ctx doesn't end. #2417 review: keptReplaced's read between
	// them is on ctx, which a signal does end: one cut short keeps and
	// counts every object, which is safe, and a SIGTERM's grace period
	// (docker stop's 10 s) is shorter than the read's bound.
	hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), interruptSaveTimeout)
	defer hcancel()
	all := p.replacedObjects()
	left, unchecked := p.ownReplaced(hctx, client, all)
	keys := slices.Sorted(maps.Keys(left))
	classes, sizes, gone := p.replacedClasses(hctx, client, append(slices.Clone(keys), slices.Sorted(maps.Keys(unchecked))...))
	// #2115 review: what S3 stores of each is what its HEAD read, exactly;
	// the size its entry records, or an estimate, only where it read none.
	for key, n := range sizes {
		for _, objects := range []map[string]replacedObject{all, left} {
			if o, ok := objects[key]; ok {
				o.stored, o.estimated = n, false
				objects[key] = o
			}
		}
	}
	p.noteUnchecked(all, unchecked, gone, func(key string, o replacedObject) { p.noteUndeletedIn(classes[key], o.total()) })
	keys = p.keptReplaced(ctx, keys, left, classes, gone) // #2381 review round 2
	// #2381 review round 3: the deletes on a bound of their own, after
	// keptReplaced's read, which has one too.
	dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), interruptSaveTimeout)
	defer dcancel()
	deleted := 0
	warn := func(key, why string) {
		o, ok := left[key]
		what := "a stored object this resume left out of the manifest"
		if ok {
			what = o.what
		}
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not delete s3://%s/%s, %s: %s. No manifest lists it, and it may still be "+
			"stored and billed until you delete it; the budget counts it\n", p.config.S3Bucket, key, what, why)
		if ok {
			p.noteUndeletedIn(classes[key], o.total())
		}
	}
	// #2061: a key is booked deleted only when the answer lists it so, or a
	// HEAD finds it gone (manifest.DeleteConfirmed, #2035). A Quiet delete's
	// answer lists only the keys S3 couldn't delete, so an empty 200 from a
	// store that deleted nothing booked the early deletion of each object it
	// still held, and said it deleted them. A batch whose request fails
	// doesn't stop the others.
	for i := 0; i < len(keys); i += manifest.DeleteBatch {
		batch := keys[i:min(i+manifest.DeleteBatch, len(keys))]
		done, failed, err := manifest.DeleteConfirmed(dctx, client, p.config.S3Bucket, batch, nil)
		confirmed := make(map[string]bool, len(done))
		for _, k := range done {
			confirmed[k] = true
		}
		why := manifest.FailedOf(failed)
		for _, key := range batch {
			switch {
			case gone[key]:
				// #2056 review round 2 (N1): S3 doesn't hold it, so it was
				// billed for nothing, and is booked as neither.
			case confirmed[key]:
				p.noteReplacedDeleted(classes[key], left[key].total())
				deleted++
			case err != nil:
				warn(key, manifest.DeleteCause(err).Error())
			default:
				warn(key, why[key])
			}
		}
	}
	if deleted > 0 {
		p.infof("🧹 Deleted %d stored %s this resume left out of the manifest\n", deleted,
			plural(deleted, "object", "objects"))
	}
}

// storedManifest is what a read-back of the final manifest's key found after
// a write of it failed (#1622).
type storedManifest int

const (
	storedUnknown storedManifest = iota // the key couldn't be read back
	storedNone                          // nothing is there, or the write sent nothing
	storedOurs                          // the object this run sent
	storedOther                         // another object: another upload's manifest
	// storedPending: nothing is there yet, but S3 got an attempt of the
	// write it didn't refuse, which it can still store (#3136).
	storedPending
)

// finalManifestStored reads the final manifest's key back after a write that
// failed, to tell whether S3 stored sent, the object the write sent, all the
// same: a write fails when the response to its first attempt and to every
// retry is lost, as when the network drops after S3 answers. It compares
// bytes, as the CreateOnly write's own check does (#1515), so it holds for an
// --encrypt-manifest upload too, whose bytes carry a data key drawn for this
// write; no KMS call is needed. A client that can't read the key back gives
// storedUnknown, as a failed read does.
func (p *Pipeline) finalManifestStored(ctx context.Context, sent *manifest.SentObject) (storedManifest, error) {
	if sent == nil || sent.Key == "" {
		return storedNone, nil
	}
	client, ok := p.config.S3Client.(manifest.ObjectGetter)
	if !ok {
		return storedUnknown, fmt.Errorf("the S3 client (%T) can't read it", p.config.S3Client)
	}
	ours, err := sent.Stored(ctx, client)
	switch {
	case err == nil && ours:
		return storedOurs, nil
	case err == nil:
		return storedOther, nil
	case manifest.IsNotFound(err):
		return storedNone, nil
	}
	return storedUnknown, err
}

// WriteRefused reports whether S3 answered a manifest's write with a 4xx
// error, which says it stored nothing: AccessDenied, a disabled KMS key,
// EntityTooLarge. The conditional write's 412 PreconditionFailed and 409
// ConditionalRequestConflict are the exception, since they say an object is
// at the key. 501 NotImplemented, a store's answer to a conditional write it
// doesn't implement, stored nothing either (#3138). A transport error, a lost
// response or another 5xx says neither, so only those are read back (#1622).
// A deletion-only sync version, whose manifest the pipeline doesn't write,
// settles its write by it too (#1933).
//
// #3136: err is the last attempt's. An earlier one S3 didn't refuse can be
// stored all the same, so the final manifest's write is settled by each of
// its attempts (WriteAttempts.RefusedEach), not by err.
func WriteRefused(err error) bool {
	var re *awshttp.ResponseError
	return errors.As(err, &re) && refusedStatus(re.HTTPStatusCode())
}

// manifestWriteFailed settles a run whose final manifest write returned err,
// by what is stored at the manifest's key (#1622). sent is the object the
// write sent. Such a run used to count as failed, even when S3 had stored the
// manifest and only the responses were lost, and its cleanup then deleted the
// objects the stored manifest names. In a sync that lost each changed file's
// only copy, silently: the next cycle found the stored version, matching the
// source, and wrote nothing.
//
//   - This run's manifest: the upload is complete.
//   - Nothing, when S3 refused each attempt of the write, or another
//     upload's manifest (#1436): the run failed. Cleanup may run, except
//     over another upload's objects (uploadIDTaken).
//   - It can't be told, or nothing is there yet but an attempt S3 didn't
//     refuse can still be stored (#3136): the run is interrupted, so nothing
//     is deleted and the resume state is kept (manifestUnconfirmed).
//
// refusedEach is whether each attempt of the write stored nothing
// (WriteAttempts.RefusedEach); manifestWriteStored says how it settles
// the write.
//
// A write the caller cancelled (#1439) is an interrupted run unless the
// manifest is this run's (interruptedManifestWrite). The key is read on a
// context the cancel didn't reach.
func (p *Pipeline) manifestWriteFailed(ctx context.Context, result *Result, sent *manifest.SentObject, refusedEach bool,
	err error) {
	stored, rerr := p.manifestWriteStored(ctx, sent, refusedEach)
	switch {
	case stored == storedOurs:
		p.infof("✅ Manifest uploaded: s3://%s/%s (stored; the response to its write was lost)\n", p.config.S3Bucket, sent.Key)
		if stamp, ok := sent.Stamp(); ok {
			result.ManifestStamp = &stamp // #1843 review round 2: as a write whose response arrived reports it
		}
		p.finishManifestWrite(ctx)
		return
	case ctx.Err() != nil:
		p.markInterrupted(ctx, result, p.interruptedManifestWrite(sent, stored, err, rerr))
		return
	case stored == storedUnknown, stored == storedPending:
		p.manifestUnconfirmed(ctx, result, sent, err, rerr)
		return
	case stored == storedOther && !errors.Is(err, manifest.ErrManifestExists):
		err = fmt.Errorf("%w: s3://%s/%s (the write failed: %w)", manifest.ErrManifestExists, p.config.S3Bucket, sent.Key, err)
	}
	// err says "failed to upload manifest" already, as the manifest package
	// wraps it; only another upload's manifest at the key needs saying (#1436).
	if errors.Is(err, manifest.ErrManifestExists) {
		err = p.manifestWriteError("final manifest", err)
	}
	result.Success = false
	result.Errors = append(result.Errors, err)
	p.mu.Lock()
	p.errors = append(p.errors, err)
	p.mu.Unlock()
	// On stderr, as an error is: it used to go to stdout. Not every caller
	// prints result.Errors, so the line stays.
	_, _ = fmt.Fprintln(termsafe.Stderr(), p.manifestNotWritten(err))
	// #1899: every file was stored, and nothing is at the manifest's key, so
	// the run keeps what a resume needs to write it, as a failed chunk's run
	// does. Not under another upload's ID (storedOther): its partial manifest
	// and local state are that upload's. The #3154 review, round 5, 1: nor
	// a resume's that found a final manifest stored at the key. Its local
	// state is what its savers left, and it deletes none: its error names
	// what to run by the state it finds (storedWhileResuming).
	if stored == storedNone {
		p.keepResumeState(ctx, true)
	}
}

// interruptedManifestWrite is the error of a run the caller cancelled as it
// wrote its final manifest, sent, whose write failed with err and left
// stored at its key, with rerr the read-back's error (#1439). #3160: when S3
// may yet store the write, as an attempt it didn't refuse got no answer
// (storedPending), or the key couldn't be read (storedUnknown), it is a
// *ManifestWriteInterruptedError, so a caller doesn't say to delete what the
// manifest may yet name. A migration said to `cargoship delete` the upload,
// and removed the files a resume would finish it from.
func (p *Pipeline) interruptedManifestWrite(sent *manifest.SentObject, stored storedManifest, err, rerr error) error {
	if stored == storedPending || stored == storedUnknown {
		return &ManifestWriteInterruptedError{Bucket: p.config.S3Bucket, Key: sent.Key, Err: err, ReadErr: rerr,
			Sent: sent.Expected()}
	}
	return fmt.Errorf("upload interrupted while writing the final manifest: %w", err)
}

// manifestWriteStored is what is at the final manifest's key after its
// write, of sent, failed (#1622), and the read-back's error.
// refusedEach is whether each attempt of the write stored nothing
// (WriteAttempts.RefusedEach): S3 refused it, or it was never sent.
//
// The key isn't read when the write already settled it: the write's own
// check found another upload's manifest there (sent.Taken), or no attempt
// of it can be stored, so nothing is. A read could only fail or say so
// again, and a failed one made such a run "may or may not be stored": a
// network that dropped before the write was sent fails the read too.
//
// #3136: nor does nothing at the key settle any other write. An attempt S3
// got and didn't answer, or answered with a 5xx, can be stored after the
// read, and a run that took the read for the write's end deleted what the
// manifest then published names. So can the object a 412 or a 409 says is
// at the key, or about to be. Such a write is storedPending. The last
// attempt's refusal doesn't settle it either: a retry's 403 doesn't undo
// the attempt before it.
func (p *Pipeline) manifestWriteStored(ctx context.Context, sent *manifest.SentObject,
	refusedEach bool) (storedManifest, error) {
	switch {
	case sent != nil && sent.Taken:
		return storedOther, nil
	case refusedEach:
		return storedNone, nil
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), interruptSaveTimeout)
	defer cancel()
	stored, rerr := p.finalManifestStored(rctx, sent)
	if stored == storedNone {
		return storedPending, nil
	}
	return stored, rerr
}

// manifestUnconfirmed ends a run whose final manifest, sent, may or may not
// be stored (#1622): its write failed with werr, and reading the key back
// failed with rerr, or, for a nil rerr, found nothing there though an
// attempt of the write S3 didn't refuse can still be stored (#3136). A
// stored manifest would name every object the run stored, so the run is
// interrupted, not failed: nothing is cleaned up, and the resume state is
// kept. It prints nothing: the caller reports the error in result.Errors,
// with what to run next.
func (p *Pipeline) manifestUnconfirmed(ctx context.Context, result *Result, sent *manifest.SentObject, werr, rerr error) {
	p.markInterrupted(ctx, result, &ManifestUnconfirmedError{Bucket: p.config.S3Bucket, Key: sent.Key, WriteErr: werr,
		ReadErr: rerr, Sent: sent.Expected()})
}

// ManifestUnconfirmedError is the error of a run whose final manifest may or
// may not be stored (#1622): its write failed, as a write does when the
// response to every attempt is lost, and its key couldn't be read back to
// tell, or was read back with nothing there while an attempt S3 didn't
// refuse can still be stored (#3136). Nothing was deleted, and the run's
// Result is Interrupted: a rerun finishes the upload. Its message doesn't
// say how to rerun; each caller adds that, since upload, resume and sync
// each rerun differently.
type ManifestUnconfirmedError struct {
	Bucket, Key string
	WriteErr    error // the write's error
	// ReadErr is the read-back's error. It is nil when the read found
	// nothing at the key, but an attempt of the write that S3 didn't
	// refuse can still be stored there (#3136).
	ReadErr error
	// Sent is the object the write sent, as a listing would report it
	// (manifest.SentObject.Expected), so a caller that can list the key,
	// but not read it, can tell later whether it was stored (#1952).
	Sent manifest.ObjectStamp
}

// Error says the final manifest may or may not be stored, why, and that
// nothing was deleted.
func (e *ManifestUnconfirmedError) Error() string {
	if e.ReadErr == nil {
		return fmt.Sprintf("the final manifest s3://%s/%s may or may not be stored: its write failed (%v), and a read "+
			"of the key found nothing there, but S3 got an attempt of the write that it didn't refuse, which it can "+
			"still store, so the manifest may yet appear. Nothing was deleted, so every object it would name is kept",
			e.Bucket, e.Key, e.WriteErr)
	}
	return fmt.Sprintf("the final manifest s3://%s/%s may or may not be stored: its write failed (%v), and reading it back "+
		"failed (%v). Nothing was deleted, so every object it would name is kept",
		e.Bucket, e.Key, e.WriteErr, e.ReadErr)
}

// Unwrap returns the write's error and the read-back's, if it failed.
func (e *ManifestUnconfirmedError) Unwrap() []error {
	if e.ReadErr == nil {
		return []error{e.WriteErr}
	}
	return []error{e.WriteErr, e.ReadErr}
}

// ManifestWriteInterruptedError is the error of a run the caller cancelled
// as it wrote its final manifest (#1439), which S3 may yet store (#3160): an
// attempt of the write that S3 didn't refuse got no answer, and a read of
// the key found nothing there, or couldn't tell. A stored manifest would
// name every object the run stored, so nothing was deleted, and the resume
// state is kept: a resume writes the manifest if it isn't stored, and says
// the upload completed if it is. A delete of the upload, before the write
// landed, removed what the manifest then names.
//
// #3182: it is a write that may be stored, as a *ManifestUnconfirmedError's
// is, so a caller records it as one (Unconfirmed): a ghostship cycle stopped
// by the agent's signal records the version for its next cycle to look for,
// and no caller's advice says to delete the upload.
type ManifestWriteInterruptedError struct {
	Bucket, Key string
	Err         error // the write's error
	// ReadErr is the read-back's error, nil when the read found nothing at
	// the key.
	ReadErr error
	// Sent is the object the write sent, as a listing would report it
	// (manifest.SentObject.Expected).
	Sent manifest.ObjectStamp
}

// Unconfirmed returns the write as a *ManifestUnconfirmedError, the error of
// a write that may or may not be stored: what a caller records of one, and
// what it tells by, is the same for both (#3182).
func (e *ManifestWriteInterruptedError) Unconfirmed() *ManifestUnconfirmedError {
	return &ManifestUnconfirmedError{Bucket: e.Bucket, Key: e.Key, WriteErr: e.Err, ReadErr: e.ReadErr, Sent: e.Sent}
}

// Error says the run was interrupted as it wrote its final manifest, which
// may yet be stored, and that nothing was deleted.
func (e *ManifestWriteInterruptedError) Error() string {
	return fmt.Sprintf("upload interrupted while writing the final manifest: %v. S3 got an attempt of the write "+
		"that it didn't answer, so the manifest may yet be stored at s3://%s/%s. Nothing was deleted, so every "+
		"object it would name is kept", e.Err, e.Bucket, e.Key)
}

// Unwrap returns the write's error.
func (e *ManifestWriteInterruptedError) Unwrap() error { return e.Err }

// markInterrupted records on result that the caller cancelled the run (#1244)
// and saves its resume state. Nothing is cleaned up on a cancelled context.
func (p *Pipeline) markInterrupted(ctx context.Context, result *Result, err error) {
	result.Success = false
	result.Interrupted = true
	result.Errors = append(result.Errors, err)
	p.saveInterruptedState(ctx)
	result.PartialManifestStored = p.partialStored.Load() // #2392 review
}

// keepResumeState runs instead of uploadManifest when a chunk or the scan failed
// (#902, #999). It writes
// one last partial-manifest snapshot so resume starts from the latest state rather than
// the last periodic save, and saves the local state too (#1860). With
// CleanupOnFailure the uploaded chunks and the partial manifest are deleted next
// anyway, so the snapshot is skipped. A resumed run is the exception: its cleanup
// keeps the recorded chunks and the partial manifest (#1009), so the snapshot is
// what records this run's chunks alongside the earlier runs'.
//
// #1860: the local state, which `cargoship resume` reads, was the savers' to
// save, once the first chunk was stored. haltSavers stops them before that
// save when the store lands just before it (#1827), and a run that stored
// nothing never had one, so a failed run with cleanup off kept its chunks and
// its partial manifest and no local state, and `cargoship resume <id>` said
// "state file not found". It is saved here as the interrupted run's is
// (saveInterruptedState). A resumed run saves the state it continues (#1722).
//
// #1899: it runs too when every file was stored (allStored) and the final
// manifest's write failed with nothing stored at its key, as when S3 refuses
// it. Such a run kept only its chunks, named by nothing, as the savers' first
// save loses to haltSavers in a one-chunk run, and its line said the next run
// uploads the failed files again, though none failed.
//
// #1917 review: a run that keeps nothing, as cleanup deletes what it stored,
// says the next run uploads this run's files again, not the failed ones only.
// The save runs on a context a cancel doesn't end, as saveInterruptedState's
// does: a cancel after the caller's check for one failed it.
func (p *Pipeline) keepResumeState(ctx context.Context, allStored bool) {
	keep := p.config.EnablePartialManifest && (!p.config.CleanupOnFailure || p.resumeKeepsRecorded())
	switch {
	case !allStored && keep:
		termsafe.Println("Upload incomplete: the final manifest was not written, so the next run uploads the failed files again")
	case !allStored:
		termsafe.Println("Upload incomplete: the final manifest was not written, so the next run uploads this run's files again")
	case keep:
		termsafe.Println("Upload incomplete: every file was stored, but the final manifest was not written; resuming the upload writes it")
	default:
		termsafe.Println("Upload incomplete: every file was stored, but the final manifest was not written, so the next run uploads them again")
	}
	if !keep {
		return
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.interruptSaveBound())
	defer cancel()
	if err := p.savePartialManifest(saveCtx); err != nil {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: failed to save the partial manifest for resume: %v\n", err)
	}
	if p.config.EnableLocalState && p.uploadState != nil {
		if err := p.saveLocalState(); err != nil {
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Warning: failed to save the local resume state: %v\n", err) // #1440: not on stdout
		}
	}
}

// recordTransferMode notes in the local resume state whether this upload stores
// its files directly or in chunks (#1282). The first save happens once the
// first chunk or file is stored, after this.
//
// A state with no settings is one saved before #1011 recorded them, which a
// resumed run continues (#1722). It records none: settings holding only the
// mode read as settings recorded with their zero values, so a resume of the
// upload took it as started without --auto-tier, and refused one with it. A
// resume of such a state takes the mode from what its partial manifest stored
// (keepStoredTransferMode, #1338).
func (p *Pipeline) recordTransferMode(direct bool) {
	if p.uploadState == nil {
		return
	}
	mode := resume.TransferModeChunked
	if direct {
		mode = resume.TransferModeDirect
	}
	p.uploadStateMu.Lock()
	defer p.uploadStateMu.Unlock()
	st := p.uploadState.(*resume.UploadState)
	if st.Settings == nil {
		return
	}
	st.Settings.TransferMode = mode
}

// markFirstStored records that the first chunk (or direct file) is stored, which
// triggers the first resume-state save (#1244).
func (p *Pipeline) markFirstStored() {
	if p.firstStored == nil {
		return
	}
	p.firstStoredOnce.Do(func() { close(p.firstStored) })
}

// storedData reports whether the run stored a chunk or a direct file: whether
// markFirstStored has run (#2627).
func (p *Pipeline) storedData() bool {
	if p.firstStored == nil {
		return false
	}
	select {
	case <-p.firstStored:
		return true
	default:
		return false
	}
}

// haltSavers stops the resume-state savers and waits for a save in flight
// (#1244). The final manifest deletes the partial manifest and the local state,
// and a first-chunk save that was still running then put them back, so the next
// `upload --resume` found a completed upload to refuse. The failure paths save
// their own last snapshot after this.
func (p *Pipeline) haltSavers() {
	if p.saversStop == nil {
		return
	}
	p.saversStopOnce.Do(func() { close(p.saversStop) })
	p.saversWG.Wait()
}

// interruptSaveTimeout bounds a resume-state save once the run is cancelled:
// the interrupt's own save, which runs on a context the interrupt didn't
// cancel, and a periodic save in flight at the interrupt (periodicSave).
// haltSavers waits for the second before the first starts, so an interrupt
// can take up to twice this to save its state and return (#1779 review round
// 2), which a supervisor's grace period before it kills the process has to
// allow for.
const interruptSaveTimeout = 30 * time.Second

// interruptSaveBound is p.saveBound, or interruptSaveTimeout when it is unset.
func (p *Pipeline) interruptSaveBound() time.Duration {
	if p.saveBound > 0 {
		return p.saveBound
	}
	return interruptSaveTimeout
}

// saveInterruptedState saves the partial manifest and the local resume state of
// a run the caller cancelled (#1244), so `--resume` continues from what it
// stored. ctx is already cancelled; the saves get a bounded one of their own.
//
// The local state is saved even when nothing is recorded as stored yet: a PUT
// in flight at the interrupt may have stored its object, and only a resume
// under the same upload ID replaces it rather than orphaning it (#1359).
func (p *Pipeline) saveInterruptedState(ctx context.Context) {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.interruptSaveBound())
	defer cancel()
	partial, local := false, false
	if p.config.EnablePartialManifest && p.manifestBuilder != nil && p.config.UseRealS3 {
		if err := p.savePartialManifest(saveCtx); err != nil {
			_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: failed to save the partial manifest for resume: %v\n", err)
		} else {
			partial = true
		}
	}
	if p.config.EnableLocalState && p.uploadState != nil {
		if err := p.saveLocalState(); err != nil {
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Warning: failed to save the local resume state: %v\n", err) // #1440: not on stdout
		} else {
			local = true
		}
	}
	if msg := interruptedMessage(p.config.UploadID, partial, local); msg != "" {
		termsafe.Print(msg)
	}
}

// interruptedMessage is what an interrupted run prints, given which of its
// resume states it saved: the partial manifest in S3, and the local state (a
// ghostship cycle saves no partial manifest). #1722: it said "the resume
// state is saved" when only the partial manifest was, as on every resumed
// run, which saved no local state.
//
// #2314 (#1742 item 2): it says nothing of how to continue the run. It said
// "run the same command with --resume" for every run, which only upload and
// create upload take: sync, migrate, `cargoship resume` and a ghostship
// cycle each continue another way, which the command's own error names.
func interruptedMessage(uploadID string, partial, local bool) string {
	var saved string
	switch {
	case local:
		saved = "the resume state is saved"
	case partial:
		saved = "its partial manifest is saved in S3, but its local resume state isn't"
	default:
		return ""
	}
	return fmt.Sprintf("\nUpload %s interrupted: the chunks stored so far are kept and %s\n", uploadID, saved)
}

// savePartialManifestPeriodically saves the partial manifest to S3 once the
// first chunk is stored, then on every tick (Issue #157: Resume capability;
// #1244: the first save waited for the first 30 s tick).
func (p *Pipeline) savePartialManifestPeriodically(ctx context.Context) {
	interval := p.config.PartialManifestSaveInterval
	if interval == 0 {
		interval = 30 * time.Second // Default: 30s
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	first := p.firstStored
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.saversStop:
			return
		case <-first:
			first = nil // once
		case <-ticker.C:
		}
		// The interrupted run saves its own snapshot. #1779 review round 2: nor
		// does a save start once haltSavers has begun, which the select may
		// not have chosen when a tick was ready too.
		if ctx.Err() != nil || p.saversHalting() {
			return
		}
		p.periodicSave(ctx)
	}
}

// saversHalting reports whether haltSavers has begun.
func (p *Pipeline) saversHalting() bool {
	select {
	case <-p.saversStop:
		return true
	default:
		return false
	}
}

// errSaveAbandoned is the cause of a periodic save's cancellation once the
// run's interrupt has given it its bound (#1779 review round 2).
var errSaveAbandoned = errors.New("abandoned at its bound after the interrupt")

// periodicSave makes one of savePartialManifestPeriodically's saves (#1779).
// It runs on a context the run's cancellation doesn't cancel. A save
// cancelled while its PUT was in flight is abandoned, not undone: S3 may
// still store the request it received, and the emulator does, after the
// interrupt's own save, a newer snapshot. The partial manifest then recorded
// fewer files than the upload had stored. haltSavers waits for this save, so
// the interrupt's is the last one written.
//
// #1779 review round 2: the save has no deadline while the run is live, as
// before #1779, so a large partial manifest on a slow link is stored. It had
// the interrupt's bound, so every such save failed, and an interrupted upload
// had no resume point in S3. Once the run is cancelled, the save has
// interruptSaveBound more, and is then abandoned with a warning, since S3 may
// still store it after the interrupt's own save. That costs no data, as a
// resume uploads again what the partial manifest doesn't record, only work.
func (p *Pipeline) periodicSave(ctx context.Context) {
	saveCtx, abandon := context.WithCancelCause(context.WithoutCancel(ctx))
	defer abandon(nil)
	bound := p.interruptSaveBound()
	// A timer that fires once the save is over cancels nothing.
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(bound, func() { abandon(errSaveAbandoned) }) })
	defer stop()
	err := p.savePartialManifest(saveCtx)
	switch {
	case err == nil:
	case errors.Is(context.Cause(saveCtx), errSaveAbandoned):
		_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: the partial-manifest save in flight at the interrupt was abandoned after %s: S3 may still "+
			"store it after the interrupt's own save, so the partial manifest may record fewer files than were stored, "+
			"and a resume may upload those again\n", bound)
	default:
		// Log warning but don't fail the upload
		_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: Failed to save partial manifest: %v\n", err)
	}
}

// savePartialManifest saves the current manifest state to S3 as manifest.partial.json.gz (Issue #157)
func (p *Pipeline) savePartialManifest(ctx context.Context) error {
	if p.manifestBuilder == nil {
		return fmt.Errorf("manifest builder not initialized")
	}

	builder := p.manifestBuilder.(*manifest.Builder)

	// Skip if nothing is stored yet: no chunk and no direct-mode file. A direct
	// upload stores files without chunks, so checking chunks alone meant its
	// partial manifest was never written, and its resume sent every file again
	// (#1318).
	if builder.ChunkCount() == 0 && builder.StoredFileCount() == 0 {
		return nil
	}

	// #1851: the files stored since the last save took them, which this
	// snapshot records: the uploader recorded each in the builder before
	// waitForCompletion noted it, so taking them before the snapshot leaves
	// none out. Once the snapshot is stored, their access records go.
	//
	// Keep the take before SnapshotJSON (#1955 review round 2, N1; no test
	// pins the order). Taken after it, a file noted between the two isn't in
	// the snapshot, and its record would go with the snapshot stored, though
	// that partial manifest doesn't record the file. A resume would then tier
	// it by its access time now.
	stored := p.takeStoredUnsaved()
	var sent, saved bool
	defer func() { p.settleStoredUnsaved(stored, sent, saved) }()

	// Serialize the current (non-finalized) state. #1008: under the builder's
	// lock, and under manifestMu so a chunk's records are all in or all out. This
	// serialised builder.Build()'s result after the lock was released, while the
	// uploaders kept appending to it: a data race that could save a torn resume
	// snapshot or crash on a torn slice.
	p.manifestMu.Lock()
	snap, err := builder.SnapshotJSON()
	p.manifestMu.Unlock()
	if err != nil {
		return fmt.Errorf("failed to serialize partial manifest: %w", err)
	}

	// Compress with gzip. #913: an --encrypt-manifest upload's partial manifest
	// is encrypted too; it used to be written in plaintext, leaving the full file
	// list readable for an interrupted upload.
	var manifestBytes []byte
	if p.config.EncryptManifest {
		kmsClient, kerr := p.manifestKMS()
		if kerr != nil {
			return kerr
		}
		manifestBytes, err = snap.Encrypted(ctx, kmsClient, p.config.KMSKeyID)
	} else {
		manifestBytes, err = snap.Compressed()
	}
	if err != nil {
		return fmt.Errorf("failed to serialize partial manifest: %w", err)
	}

	s3Key := p.partialManifestKeys()[0]

	// Upload to S3 using the same S3 client (#384: transfermanager).
	s3Client := p.config.S3Client.(*s3.Client)
	uploader := s3transport.NewTransferClient(s3Client, func(o *transfermanager.Options) {
		o.PartSizeBytes = 5 * 1024 * 1024 // 5MB parts
		// #522: skip the SDK's default per-upload CRC32 (redundant with our SHA-256).
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})

	input := &transfermanager.UploadObjectInput{
		Bucket:      aws.String(p.config.S3Bucket),
		Key:         aws.String(s3Key),
		Body:        bytes.NewReader(manifestBytes),
		ContentType: aws.String("application/gzip"),
		Metadata: map[string]string{
			"cargoship-manifest-version": "1.0-partial",
			"cargoship-upload-id":        p.config.UploadID,
			"cargoship-file-count":       fmt.Sprintf("%d", snap.Files),
			"cargoship-chunk-count":      fmt.Sprintf("%d", snap.Chunks),
			"cargoship-last-updated":     time.Now().Format(time.RFC3339),
		},
	}
	// #1016: the partial manifest lists every file stored so far, so it is stored
	// under the data's KMS key, like the chunks and the final manifest (#946,
	// #1084). It used to carry no SSE fields and land under the bucket default.
	if sse := p.config.dataSSE(); sse != "" {
		input.ServerSideEncryption = tmtypes.ServerSideEncryption(string(sse))
		input.SSEKMSKeyID = aws.String(p.config.dataKMSKeyID())
	}

	sent = true
	_, err = uploader.UploadObject(ctx, input)
	if err != nil {
		return fmt.Errorf("failed to upload partial manifest to S3: %w", err)
	}
	saved = true
	p.partialStored.Store(true) // #2392 review

	return nil
}

// saveLocalStatePeriodically saves upload state to local disk once the first
// chunk is stored, then on every tick (Issue #119; #1244: the first save waited
// for the first 30 s tick, so a run killed before it left nothing to resume).
func (p *Pipeline) saveLocalStatePeriodically(ctx context.Context) {
	interval := p.config.LocalStateSaveInterval
	if interval == 0 {
		interval = 30 * time.Second // Default: 30s
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	first := p.firstStored
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.saversStop:
			return
		case <-first:
			first = nil // once
		case <-ticker.C:
		}
		// #1827: as savePartialManifestPeriodically checks after its select. The
		// interrupted run saves its own state, and so does a failed one that
		// keeps what it stored (keepResumeState, #1860), and haltSavers waits
		// for this one, so a save here then was only a wasted write; but none
		// starts.
		if ctx.Err() != nil || p.saversHalting() {
			return
		}
		if err := p.saveLocalState(); err != nil {
			// Log warning but don't fail the upload. #1440: on stderr, not stdout.
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Warning: failed to save the local resume state: %v\n", err)
		}
	}
}

// saveLocalState saves the current upload state to local disk (Issue #119)
func (p *Pipeline) saveLocalState() error {
	if p.uploadState == nil {
		return fmt.Errorf("upload state not initialized")
	}

	p.uploadStateMu.Lock()
	state := p.uploadState.(*resume.UploadState)

	// Update progress from pipeline tracker. #1438: the totals were never set,
	// so every state recorded 0 of 0, and the completed counts included failed
	// and cancelled chunks. Both are now the scan's and the stored chunks'.
	//
	// #1722: a resumed run continues the state an earlier run saved, and until
	// its scan and the chunks it skips catch up, its counts are below the
	// recorded ones. A save never moves them back: `resume list` and the
	// prompt's <1% rule read them. A fresh run's counts only grow.
	// (The package's own max takes ints.)
	atLeast := func(recorded *int64, now int64) {
		if now > *recorded {
			*recorded = now
		}
	}
	p.progress.mu.RLock()
	atLeast(&state.TotalFiles, p.progress.progress.TotalFiles)
	atLeast(&state.TotalBytes, p.progress.progress.TotalBytes)
	atLeast(&state.CompletedFiles, p.progress.progress.StoredFiles)
	atLeast(&state.CompletedBytes, p.progress.progress.StoredBytes)
	p.progress.mu.RUnlock()
	// #1825: and the access times the scan has tiered the files by so far.
	// #1729 review, F1: over the ones the state records. A resumed run
	// continues its upload's state (#1722), and its scan makes the records
	// again only as it goes, so replacing them dropped those of every file it
	// hadn't reached yet. The next resume tiered those by their current access
	// times, which the earlier runs' reads refreshed: it chunked them otherwise
	// and stored them again in other classes. The run's record of a file it
	// has scanned replaces the state's, as of one that changed since.
	p.accessRecordsMu.Lock()
	if s := state.Settings; s != nil && s.Tier != nil {
		//
		// #1851: and without the records a partial-manifest save dropped
		// since the last state save. The state's own record of such a file
		// goes too: merged back, it kept every record an earlier run made,
		// and a resume's scan, which makes them again, kept the rest, so a
		// chain of resumes recorded the whole source again. None is left once
		// every file recorded is stored.
		if len(p.accessRecords) > 0 || len(p.droppedRecords) > 0 {
			merged := make(map[string]string, len(s.Tier.AccessRecords)+len(p.accessRecords))
			maps.Copy(merged, s.Tier.AccessRecords)
			maps.Copy(merged, p.accessRecords)
			for _, rel := range p.droppedRecords {
				delete(merged, rel)
			}
			s.Tier.AccessRecords = nil
			if len(merged) > 0 {
				s.Tier.AccessRecords = merged
			}
		}
	}
	// #1955 review round 2 (L1): every save takes the dropped records, a
	// state with no tier settings too (one saved before #1011, resumed with
	// --auto-tier), which records none. They grew for the whole run there.
	p.droppedRecords = nil
	p.accessRecordsMu.Unlock()

	// Save to disk with atomic write
	err := resume.SaveState(state)
	p.uploadStateMu.Unlock()

	if err != nil {
		return fmt.Errorf("failed to save state to disk: %w", err)
	}

	return nil
}

// recordAccessTime records atime, the access time the scan tiered the file
// at rel (its slash-separated path relative to the source) by, with the
// modification time, size and identity st, the scan's stat, gives of the file,
// for the local resume state. A resume tiers the file by it while it is the
// same file (#1825, #1835 review). Only a tier-aware run that keeps a state
// records them. A resumed run continues its upload's state (#1722), and
// records the access times it tiered by, which for a file the state records
// are the recorded ones, so they stay. p may be nil.
func (p *Pipeline) recordAccessTime(rel string, atime time.Time, st scanStat) {
	if p == nil || p.uploadState == nil || rel == "" || atime.IsZero() ||
		p.config.TierSelector == nil || !p.config.TierSelector.Enabled {
		return
	}
	r := RecordedAccess{AccessTime: atime, ModTime: st.mtime, Size: st.size, ID: st.id}.String()
	p.accessRecordsMu.Lock()
	if p.accessRecords == nil {
		p.accessRecords = map[string]string{}
	}
	p.accessRecords[rel] = r
	p.accessRecordsMu.Unlock()
}

// noteStored notes the files of job, which is stored, for the next
// partial-manifest save to drop the access records of once it is stored
// (#1851). A resume skips such a file's stored chunk, and when a change to
// the source makes it upload the file again, tiers it in the class it was
// stored in (storedTier, #1955 review round 2), so it needs no record of the
// file. A file split across chunks keeps its record, since its other parts
// can be in a chunk not yet stored. Only a run whose partial manifests
// record what it stores notes any: one with the multi-prefix or the direct
// uploader, not the single-prefix uploader, whose chunks the manifest builder
// never records.
func (p *Pipeline) noteStored(job *Job) {
	if job == nil || !p.config.EnablePartialManifest || !p.config.UseRealS3 ||
		p.manifestBuilder == nil || (p.multiPrefixUploader == nil && p.directUploader == nil) {
		return
	}
	p.accessRecordsMu.Lock()
	defer p.accessRecordsMu.Unlock()
	if p.accessRecords == nil || p.saveUnsure {
		return
	}
	for _, f := range job.keptFiles() { // #1766: a file left out isn't stored
		if f.TotalParts > 1 {
			continue
		}
		if rel := scanRelPath(p.scanRoot, filepath.FromSlash(f.Path)); rel != "" {
			p.storedUnsaved = append(p.storedUnsaved, rel)
		}
	}
}

// takeStoredUnsaved returns the files noteStored has noted since it was last
// called, for a partial-manifest save to settle (settleStoredUnsaved).
func (p *Pipeline) takeStoredUnsaved() []string {
	p.accessRecordsMu.Lock()
	defer p.accessRecordsMu.Unlock()
	stored := p.storedUnsaved
	p.storedUnsaved = nil
	return stored
}

// settleStoredUnsaved settles stored, the files a partial-manifest save took
// (takeStoredUnsaved), once the save is over (#1851). A save that stored its
// snapshot drops their access records. One that failed before it sent the
// snapshot gives them back to the next save. One that failed after can
// still be stored after a later save, which would then record fewer files
// than the state's records assume, so no record is dropped from then on.
func (p *Pipeline) settleStoredUnsaved(stored []string, sent, saved bool) {
	p.accessRecordsMu.Lock()
	defer p.accessRecordsMu.Unlock()
	switch {
	case sent && !saved:
		p.saveUnsure, p.storedUnsaved = true, nil
	case p.saveUnsure:
	case saved:
		for _, rel := range stored {
			delete(p.accessRecords, rel)
		}
		// And from the state's, which saveLocalState merges them over.
		p.droppedRecords = append(p.droppedRecords, stored...)
	default:
		p.storedUnsaved = append(stored, p.storedUnsaved...)
	}
}

// deleteLocalState removes the local state file after successful completion (Issue #119)
func (p *Pipeline) deleteLocalState() {
	var uploadID string
	switch {
	case p.uploadState != nil:
		p.uploadStateMu.Lock()
		uploadID = p.uploadState.(*resume.UploadState).UploadID
		p.uploadStateMu.Unlock()
	case p.config.ResumeUploadID != "" && p.config.UploadID == p.config.ResumeUploadID:
		// #1244: a run under its upload's ID with no state of its own
		// (EnableLocalState off): the file is the interrupted run's. Left behind
		// once the upload completed, it made the next `upload --resume` refuse
		// the completed upload. #1439: also when the resume found no saved
		// progress and ran as a fresh upload under the ID, which turns
		// ResumeMode off; it keyed on ResumeMode. #1722: a resumed run with
		// local state on continues that state, so the case above removes it.
		uploadID = p.config.ResumeUploadID
	}
	if uploadID == "" {
		return
	}

	if err := resume.DeleteState(uploadID); err != nil {
		// Log but don't fail - state cleanup is not critical. #1438: mark it
		// completed, so nothing offers to resume it and `resume clean
		// --completed` removes it.
		_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: Failed to delete local state for %s: %v\n", uploadID, err)
		if merr := resume.MarkCompleted(uploadID); merr != nil {
			_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: Failed to mark local state for %s completed: %v\n", uploadID, merr)
		}
	}
}

// deletePartialManifest removes the partial manifest from S3 after successful
// completion (Issue #157).
//
// It is a no-op unless a partial manifest was actually written — the same condition
// that gates savePartialManifestPeriodically. Attempting the delete unconditionally
// was invisible for most identities (S3 DeleteObject on a missing key succeeds), but a
// delete-free write-only fleet agent (#613) got a 403 AccessDenied and logged a scary
// warning on every otherwise-healthy cycle (#657). Don't try to clean up something
// that was never created.
//
// #2004: nor in a ghostship cycle's resume, which `cargoship resume` runs with
// partial manifests on. The writer's role is delete-free by design, so the
// delete was refused on every such resume; the sweep's one line names the
// partial left beside the final manifest instead (reportUnnamed).
func (p *Pipeline) deletePartialManifest(ctx context.Context) {
	if !p.config.EnablePartialManifest || p.manifestBuilder == nil || !p.config.UseRealS3 ||
		p.config.SyncCycle == resume.CycleGhostship {
		return
	}
	s3Client := p.config.S3Client.(*s3.Client)
	for _, s3Key := range p.partialManifestKeys() {
		_, err := s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(p.config.S3Bucket),
			Key:    aws.String(s3Key),
		})
		if err != nil {
			// Log warning but don't fail - partial manifest cleanup is non-critical
			_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: Failed to delete partial manifest: %v\n", err)
		}
	}
}

// partialManifestKeys lists the partial manifest objects this upload may have
// written, the one it writes first. An --encrypt-manifest upload writes the
// encrypted partial, and also cleans up a plaintext one left by a run before
// #913, which exposed the file list.
func (p *Pipeline) partialManifestKeys() []string {
	// #1012: the normalized key, where readers look first ("uploads/<id>/…" at a
	// bucket root, never "/uploads/<id>/…").
	key := func(name string) string { return manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, name) }
	if p.config.EncryptManifest {
		return []string{key(manifest.PartialEncryptedManifestFileNameGZ), key(manifest.PartialManifestFileNameGZ)}
	}
	return []string{key(manifest.PartialManifestFileNameGZ)}
}

// manifestKMS returns the KMS client and checks the key that --encrypt-manifest
// needs, so a missing one is an error rather than a plaintext manifest (#913).
func (p *Pipeline) manifestKMS() (*kms.Client, error) {
	if p.config.KMSKeyID == "" {
		return nil, fmt.Errorf("manifest encryption is on but no KMS key is configured; refusing to write a plaintext manifest")
	}
	kmsClient, ok := p.config.KMSClient.(*kms.Client)
	if !ok || kmsClient == nil {
		return nil, fmt.Errorf("manifest encryption is on but no KMS client is configured; refusing to write a plaintext manifest")
	}
	return kmsClient, nil
}

// trackProgress periodically reports progress
func (p *Pipeline) trackProgress(ctx context.Context) {
	ticker := time.NewTicker(p.config.ProgressInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.reportProgress()
		}
	}
}

// reportProgress calculates and reports current progress
func (p *Pipeline) reportProgress() {
	p.progress.mu.Lock()
	defer p.progress.mu.Unlock()

	elapsed := time.Since(p.progress.progress.StartTime)
	p.progress.progress.ElapsedTime = elapsed

	// Calculate throughput
	if elapsed.Seconds() > 0 {
		p.progress.progress.FilesPerSecond = float64(p.progress.progress.FilesProcessed) / elapsed.Seconds()
		p.progress.progress.BytesPerSecond = float64(p.progress.progress.BytesProcessed) / elapsed.Seconds()
	}

	// Calculate ETA if we know total
	if p.progress.progress.TotalChunks > 0 {
		remaining := p.progress.progress.TotalChunks - p.progress.progress.ChunksCompleted
		if p.progress.progress.ChunksCompleted > 0 {
			avgTimePerChunk := elapsed / time.Duration(p.progress.progress.ChunksCompleted)
			p.progress.progress.EstimatedETA = avgTimePerChunk * time.Duration(remaining)
		}
	}

	// Call callback if registered
	if p.progress.callback != nil {
		p.progress.callback(p.progress.progress)
	}
}

// Stop gracefully stops the pipeline
func (p *Pipeline) Stop() error {
	p.cancel()

	// Stop all stages
	var errs []error

	if p.scanner != nil {
		if err := p.scanner.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("scanner stop error: %w", err))
		}
	}

	if p.archiver != nil {
		if err := p.archiver.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("archiver stop error: %w", err))
		}
	}

	if p.uploader != nil {
		if err := p.uploader.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("uploader stop error: %w", err))
		}
	}

	if p.s3Uploader != nil {
		if err := p.s3Uploader.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("s3 uploader stop error: %w", err))
		}
	}

	// Issue #166: Stop direct uploader if present
	if p.directUploader != nil {
		if err := p.directUploader.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("direct uploader stop error: %w", err))
		}
	}

	// Channels are closed by stages when they finish
	// No need to close them here

	if len(errs) > 0 {
		return fmt.Errorf("pipeline stop errors: %v", errs)
	}

	return nil
}

// GetProgress returns current pipeline progress
func (p *Pipeline) GetProgress() Progress {
	p.progress.mu.RLock()
	defer p.progress.mu.RUnlock()
	return p.progress.progress
}

// setScanTotals records the files and bytes the scan found, the totals the
// local resume state records (#1438). They were never set, so every state
// recorded 0 of 0: upload never offered to resume it, and `cargoship resume`'s
// budget gate checked nothing.
func (p *Pipeline) setScanTotals(files, bytes int64) {
	if p == nil || p.progress == nil {
		return
	}
	p.progress.mu.Lock()
	p.progress.progress.TotalFiles, p.progress.progress.TotalBytes = files, bytes
	p.progress.mu.Unlock()
}

// SetProgressCallback sets a callback for progress updates
func (p *Pipeline) SetProgressCallback(callback func(Progress)) {
	p.progress.mu.Lock()
	defer p.progress.mu.Unlock()
	p.progress.callback = callback
}

// SetScanVisited sets fn to be called with each file's path once the scan
// has read it, before the file is archived or sent. It is a hook for tests,
// which change the tree at that point (#1741, #1766); a run leaves it unset.
// Set it before Run.
func (p *Pipeline) SetScanVisited(fn func(path string)) { p.scanVisited = fn }

// GetErrors returns all errors encountered during pipeline execution
func (p *Pipeline) GetErrors() []error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]error{}, p.errors...)
}

// StoredManifest returns the final manifest object Run stored, as it sent
// it: its bucket, key and bytes. A caller that rewrites the manifest reads it
// back with SentObject.Source, and stores the rewrite only if it is still
// there, so it can't replace a manifest another command, such as balance,
// stored since (#1853). ok is false when Run stored none.
func (p *Pipeline) StoredManifest() (manifest.SentObject, bool) {
	p.manifestMu.Lock()
	defer p.manifestMu.Unlock()
	return p.storedManifest, p.storedManifest.Key != ""
}

// GetManifest returns the finalized manifest produced by the most recent Run
// call, or nil if no manifest has been finalized (e.g., manifest generation was
// disabled, or Run has not yet completed successfully).
func (p *Pipeline) GetManifest() *manifest.Manifest {
	p.manifestMu.Lock()
	defer p.manifestMu.Unlock()
	if p.finalManifest == nil {
		return nil
	}
	return p.finalManifest.(*manifest.Manifest)
}

// GetStats returns statistics for all stages
func (p *Pipeline) GetStats() map[string]StageStats {
	stats := make(map[string]StageStats)

	if p.scanner != nil {
		stats["scanner"] = p.scanner.Stats()
	}

	if p.archiver != nil {
		stats["archiver"] = p.archiver.Stats()
	}

	if p.uploader != nil {
		stats["uploader"] = p.uploader.Stats()
	}

	if p.s3Uploader != nil {
		stats["s3_uploader"] = p.s3Uploader.Stats()
	}

	// Phase 3.1: Multi-prefix parallel upload stages
	if p.router != nil {
		stats["prefix_router"] = p.router.Stats()
	}

	if p.multiPrefixUploader != nil {
		stats["s3_multiprefix_uploader"] = p.multiPrefixUploader.Stats()
	}

	return stats
}

// objectKeyFor is the object key the uploaders write a prefix-relative chunk key
// to. Cleanup uses it too, so it deletes exactly what was uploaded (#906).
func objectKeyFor(prefix, relKey string) string {
	if prefix == "" {
		return relKey
	}
	return prefix + "/" + relKey
}

// trackUploadedKey adds an S3 key to the list of uploaded keys for cleanup (Issue #158)
func (p *Pipeline) trackUploadedKey(s3Key string) {
	p.uploadedKeysMu.Lock()
	defer p.uploadedKeysMu.Unlock()
	p.uploadedKeys = append(p.uploadedKeys, s3Key)
}

// resumeKeepsRecorded reports whether this run resumed a saved upload, whose
// partial manifest records chunks that earlier runs stored (#1009).
func (p *Pipeline) resumeKeepsRecorded() bool {
	return p.config.ResumeMode && p.manifestBuilder != nil
}

// recordedKeys returns the prefix-relative keys of the chunks the manifest
// records, and the full keys of the direct objects its files record (#1338).
// It is called once the stages have finished, so nothing still writes to the
// builder.
func (p *Pipeline) recordedKeys() (chunks, files map[string]bool) {
	builder, ok := p.manifestBuilder.(*manifest.Builder)
	if !ok {
		return nil, nil
	}
	p.manifestMu.Lock()
	defer p.manifestMu.Unlock()
	m := builder.Build()
	chunks = make(map[string]bool, len(m.Chunks))
	for _, c := range m.Chunks {
		chunks[c.S3Key] = true
	}
	files = make(map[string]bool)
	for _, f := range m.Files {
		if f.S3Key != "" {
			files[f.S3Key] = true
		}
	}
	return chunks, files
}

// cleanupPartialUpload deletes uploaded chunks and partial manifest on failure (Issue #158)
func (p *Pipeline) cleanupPartialUpload(ctx context.Context) error {
	if !p.config.CleanupOnFailure || !p.config.UseRealS3 {
		return nil
	}

	s3Client := p.config.S3Client.(*s3.Client)

	// #906: the tracked keys are the prefix-relative job keys. Deleting them raw
	// missed every chunk of an upload under a prefix (while reporting them
	// deleted) and could delete an unrelated object at the bucket root.
	p.uploadedKeysMu.Lock()
	tracked := append([]string(nil), p.uploadedKeys...)
	p.uploadedKeysMu.Unlock()
	// #1628: and every chunk a PUT was sent for. S3 can hold one the run
	// counts as failed, when the responses to its PUT were lost; a key that
	// holds nothing deletes as a no-op.
	if p.multiPrefixUploader != nil {
		tracked = append(tracked, p.multiPrefixUploader.SentKeys()...)
	}
	if p.s3Uploader != nil { // #1643: the single-prefix uploader's too
		tracked = append(tracked, p.s3Uploader.SentKeys()...)
	}

	// #1009: a resumed run keeps every chunk the manifest records and the partial
	// manifest itself. That manifest is the only record of the chunks the earlier
	// runs stored; deleting it orphaned them (billed, unreferenced) and threw the
	// progress away. keepResumeState has just re-saved it with this run's chunks
	// too, so only an object this run stored and nothing records is deleted.
	resumed := p.resumeKeepsRecorded()
	var recorded, recordedFiles map[string]bool
	if resumed {
		recorded, recordedFiles = p.recordedKeys()
	} else {
		// #1244: a fresh run's cleanup deletes its chunks and its partial
		// manifest, so the local state, saved since the first chunk, would offer
		// to resume an upload with nothing left to resume. #2880 review, round
		// 6: so no `cargoship resume` continues it (Result.ResumeStateRemoved).
		defer func() {
			p.deleteLocalState()
			p.resumeStateRemoved = true
		}()
	}
	keys := make([]string, 0, len(tracked)+1)
	kept := 0
	seenChunks := make(map[string]bool, len(tracked)) // a stored chunk is sent and tracked
	for _, k := range tracked {
		if seenChunks[k] {
			continue
		}
		seenChunks[k] = true
		if recorded[k] {
			kept++
			continue
		}
		keys = append(keys, objectKeyFor(p.config.S3Prefix, k))
	}

	// #1338: the direct uploader's objects, which it never tracked, so a failed
	// direct upload deleted nothing: every stored file and the partial manifest
	// stayed in S3 with no final manifest to find them by. Their keys are full
	// keys. A resumed run keeps the ones the partial manifest records, as it
	// keeps its chunks.
	var sent []string
	if p.directUploader != nil {
		sent = p.directUploader.SentKeys()
	}
	seen := make(map[string]bool, len(sent))
	files, keptFiles := 0, 0
	for _, k := range sent {
		if seen[k] {
			continue
		}
		seen[k] = true
		if recordedFiles[k] {
			keptFiles++
			continue
		}
		keys = append(keys, k)
		files++
	}

	if kept > 0 {
		termsafe.Printf("\nKeeping the %d chunks this resumed run stored: the partial manifest records them for the next --resume\n", kept)
	}
	if keptFiles > 0 {
		termsafe.Printf("\nKeeping the %d files this resumed run stored: the partial manifest records them for the next --resume\n", keptFiles)
	}

	// #2880 review, round 3: no key to delete isn't a cleanup confirmed:
	// a run that stored data whose keys it didn't track, and its partial
	// manifest, may have left them, so Cleaned stays unset.
	if len(keys) == 0 {
		return nil
	}

	if files > 0 {
		termsafe.Printf("\n🧹 Cleaning up %d stored files...\n", files)
	} else {
		termsafe.Printf("\n🧹 Cleaning up %d partial chunks...\n", len(keys))
	}

	// Add partial manifest to cleanup list
	if !resumed {
		keys = append(keys, p.partialManifestKeys()...)
	}

	// #2004: only a key S3 holds counts. One the run sent a PUT for that never
	// landed (#1628), or a partial manifest it never saved, deletes as a
	// no-op, and was counted deleted. #2043 review L1: held counts Total and
	// Deleted only. Every key S3 refuses to delete is still reported, held or
	// not: a PUT the run gave up on can land after the one listing (#1628), and
	// S3 refuses a key per key whether it holds it or not.
	held := p.heldKeys(ctx, s3Client)
	heldIn := func(batch []string) (n int) {
		for _, k := range batch {
			if held(k) {
				n++
			}
		}
		return n
	}

	incomplete := &CleanupIncompleteError{Bucket: p.config.S3Bucket, Total: heldIn(keys)}
	for i := 0; i < len(keys); i += manifest.DeleteBatch {
		batch := keys[i:min(i+manifest.DeleteBatch, len(keys))]
		// #2037: a key counts as deleted only when the answer lists it so, or
		// a HEAD finds it gone (manifest.DeleteConfirmed, #2035). A Quiet
		// delete's answer lists only the keys S3 couldn't delete, so an empty
		// 200 from a store that deleted nothing read as every object deleted,
		// and cleanup said it was complete, of objects still stored.
		done, failed, err := manifest.DeleteConfirmed(ctx, s3Client, p.config.S3Bucket, batch, nil)
		if err != nil {
			// Best effort: the other batches are still tried.
			err = manifest.DeleteCause(err)
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not delete %d objects: %v. They may still be stored and billed, with no "+
				"manifest to find them by\n", len(batch), err)
			code := "RequestFailed"
			var apiErr smithy.APIError
			if errors.As(err, &apiErr) {
				code = apiErr.ErrorCode()
			}
			for _, k := range batch {
				incomplete.Failed = append(incomplete.Failed, CleanupFailure{Key: k, Code: code, Message: err.Error()})
				if !held(k) {
					incomplete.Unlisted++
				}
			}
			continue
		}
		// #1359: DeleteObjects answers 200 even when it deleted none of the keys,
		// and lists each one it couldn't delete under Errors. They used to be
		// counted as deleted, so cleanup reported every key and "complete".
		// #2089 review: each key sent that isn't confirmed is a failure, once
		// (manifest.Unconfirmed), as delete, prune and scuttle count them. A
		// refusal whose key XML misread ("Icon\n" for "Icon\r") names no key
		// sent, and was a failure too, unlisted, even when the key sent was
		// gone.
		for _, e := range manifest.Unconfirmed(batch, done, failed) {
			f := CleanupFailure{Key: aws.ToString(e.Key), Code: aws.ToString(e.Code), Message: aws.ToString(e.Message)}
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not delete s3://%s/%s: %s: %s. It may still be stored and billed, with no manifest "+
				"to find it by\n", p.config.S3Bucket, f.Key, f.Code, f.Message)
			incomplete.Failed = append(incomplete.Failed, f)
			if !held(f.Key) {
				incomplete.Unlisted++
			}
		}
		incomplete.Deleted += heldIn(done)
	}

	if len(incomplete.Failed) == 0 {
		termsafe.Printf("✅ Cleanup complete: %d objects deleted\n", incomplete.Deleted)
		// #2880 review: every delete confirmed, so S3 holds nothing a fresh
		// run stored. A resumed run's kept what its manifest records.
		// #2880 review, round 6: unless a PUT the run sent was never
		// answered as stored, which S3 may store after the listing and the
		// delete (#1628, above): the data is then counted, erring high.
		p.cleanedStored = !resumed && !p.sentUnconfirmed()
		return nil
	}
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Cleanup incomplete: %s\n", incomplete.summary())
	return incomplete
}

// sentUnconfirmed reports whether an uploader of this run sent a PUT that S3
// never answered as stored (#2880 review, round 6).
func (p *Pipeline) sentUnconfirmed() bool {
	return (p.multiPrefixUploader != nil && p.multiPrefixUploader.unconfirmed()) ||
		(p.s3Uploader != nil && p.s3Uploader.unconfirmed()) ||
		(p.directUploader != nil && p.directUploader.unconfirmed())
}

// heldKeys reports whether S3 holds a key under the upload's own
// uploads/<id>/, which it lists once (#2004). A key outside it is taken as
// held, and so is every key when the listing fails, as cleanup counted them
// before.
func (p *Pipeline) heldKeys(ctx context.Context, client s3.ListObjectsV2APIClient) func(string) bool {
	base := manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, "")
	listed := map[string]bool{}
	pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(p.config.S3Bucket),
		Prefix: aws.String(base)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return func(string) bool { return true }
		}
		for _, o := range page.Contents {
			listed[aws.ToString(o.Key)] = true
		}
	}
	return func(k string) bool { return listed[k] || !strings.HasPrefix(k, base) }
}

// CleanupFailure is one object a failed upload's cleanup couldn't delete.
type CleanupFailure struct {
	Key     string // the object's full key
	Code    string // S3's error code, or RequestFailed when the request got no answer
	Message string
}

// CleanupIncompleteError is the error of a failed upload's cleanup that left
// objects in S3 (#1359): S3 refused to delete some of them, or a DeleteObjects
// request failed outright. Run adds it to the result's Errors, so the upload's
// error says what is left.
type CleanupIncompleteError struct {
	Bucket  string
	Deleted int // the objects cleanup deleted
	Total   int // the objects it tried to delete
	Failed  []CleanupFailure
	// Unlisted is how many of Failed the upload's listing didn't show, so
	// Total doesn't count them: S3 refused to delete them, and may hold them,
	// as a PUT that landed after the listing stores one (#2043 review L1).
	Unlisted int
}

// summary says what e's cleanup deleted, and what it left.
func (e *CleanupIncompleteError) summary() string {
	s := fmt.Sprintf("deleted %d of %d objects", e.Deleted, e.Total)
	if left := e.Total - e.Deleted; left > 0 {
		s += fmt.Sprintf("; %d are left in S3, billed, with no manifest to find them by", left)
	}
	if e.Unlisted > 0 {
		s += fmt.Sprintf("; S3 refused to delete %d more that its listing didn't show, which a PUT that landed "+
			"since may have stored", e.Unlisted)
	}
	return s
}

// cleanupErrorShown is how many objects CleanupIncompleteError's message names.
const cleanupErrorShown = 10

// Error names the objects left, up to cleanupErrorShown of them, with S3's
// error code for each.
func (e *CleanupIncompleteError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "cleanup incomplete: deleted %d of %d objects; %d left", e.Deleted, e.Total, e.Total-e.Deleted)
	if e.Unlisted > 0 {
		fmt.Fprintf(&b, ", and %d more S3 refused to delete that its listing didn't show", e.Unlisted)
	}
	b.WriteString(":")
	for i, f := range e.Failed {
		if i == cleanupErrorShown {
			fmt.Fprintf(&b, " and %d more", len(e.Failed)-i)
			break
		}
		sep := ","
		if i == 0 {
			sep = ""
		}
		fmt.Fprintf(&b, "%s s3://%s/%s (%s)", sep, e.Bucket, f.Key, f.Code)
	}
	return b.String()
}

// CleanupError returns the error of the run's cleanup when it left objects in
// S3 (#1359), or nil.
func (r *Result) CleanupError() *CleanupIncompleteError {
	if r == nil {
		return nil
	}
	for _, err := range r.Errors {
		var ci *CleanupIncompleteError
		if errors.As(err, &ci) {
			return ci
		}
	}
	return nil
}

// recordedSourcePath is the scan root as the manifest records it: in slash form
// (#1047), and cleaned (#1782), the form the files under it take, since the walk
// joins each name to the root, which cleans it. A root of "./src" was recorded as
// written, with its files under "src/". Only the record is cleaned: the pipeline
// reads the root as given, so a ".." after a link in it names the directory the
// OS takes (#1614).
func recordedSourcePath(p string) string {
	if p == "" {
		return ""
	}
	return filepath.ToSlash(filepath.Clean(p))
}
