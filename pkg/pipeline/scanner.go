package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/detection"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/observability/tracing"
)

// caseSeer is what the scan's walk gives each name it lists to
// (manifest.CasePairs.See, #2297 review), and whether that found a pair.
type caseSeer interface {
	See(path string, dir bool) bool
}

// ScannerStage discovers files and creates chunks
type ScannerStage struct {
	config   *ScannerConfig
	output   chan<- *Job
	pool     *WorkerPool
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	mu       sync.RWMutex
	stats    StageStats
	strategy chunking.ChunkingStrategy

	// Phase 3.3: Compressed-aware chunker for optimal chunk sizing
	compressedChunker *chunking.CompressedAwareChunker

	// Magika detector for AI file type detection (Issue #30)
	magikaDetector *detection.MagikaDetector

	// Issue #34 Phase 4.1: Worker pool for parallel batch processing (4 workers)
	batchWorkerPool *WorkerPool

	// Atomic counters
	jobsProcessed  atomic.Int64
	bytesProcessed atomic.Int64

	// skippedNonRegular counts the FIFOs, sockets and device nodes the walk
	// skipped (#1010).
	skippedNonRegular atomic.Int64

	// skippedSymlinks counts the symbolic links the walk skipped (#1239).
	skippedSymlinks atomic.Int64

	// skippedRestoreTemps counts the regular files the walk left out for
	// their names, those of a stopped restore's temporary files (#2660).
	skippedRestoreTemps atomic.Int64

	// chunkIDSeq allocates globally-unique chunk IDs across batches. The chunker
	// numbers chunks 0..k-1 within each batch, and batches are processed
	// concurrently; without a global sequence, chunk IDs (and therefore the
	// "chunk-{id}" S3 keys) collide across batches and later chunk objects
	// overwrite earlier ones in S3, silently losing data on restore.
	chunkIDSeq atomic.Int64

	// includeSet is IncludeOnlyFiles as a set, built once at construction; nil
	// means no filter. The walk used to scan the slice for every file, which made
	// a first sync of n files O(n²) (#1013).
	includeSet map[string]struct{}

	// visited, when set, is called with each path the walk has visited, at
	// the end of its callback: a hook for tests to change the tree as the
	// walk runs (#1732 review round 3).
	visited func(path string)

	// casePairs, when set, looks for a directory of the source that holds
	// two names equal but for case or Unicode normalization, as verify
	// folds them (manifest.CasePairs), and keepsCase is called when the walk
	// finds one (#2297 review): the source keeps case there, whatever the
	// probe of its root found. Set for a source the probe found to ignore
	// case, to a *manifest.CasePairs but in tests, and released once the
	// walk ends.
	casePairs caseSeer
	keepsCase func()

	// Error from run() method
	runError error

	// batchErr is the first error a batch worker returned (guarded by mu).
	batchErr error

	// Manifest tracking (Issue #97)
	pipeline *Pipeline // Reference to parent pipeline for manifest tracking
}

// NewScannerStage creates a new scanner stage
func NewScannerStage(config *ScannerConfig, output chan<- *Job, pipeline *Pipeline) (*ScannerStage, error) {
	if config == nil {
		return nil, fmt.Errorf("scanner config cannot be nil")
	}
	// #1732 review round 7: a scanner built outside a run (estimate's) had
	// none, so each identity on an SMB mount read the mount table again.
	if config.mounts == nil {
		config.mounts = newSMBMounts()
	}

	// Create chunking strategy - use provided config or fall back to defaults
	chunkingConfig := config.ChunkingConfig
	if chunkingConfig == nil {
		// Default configuration (Phase 5: file splitting disabled by default for backward compatibility)
		chunkingConfig = &chunking.ChunkingConfig{
			Workers:             8,
			AvailableMemory:     4 * 1024 * 1024 * 1024, // 4GB
			GroupingStrategy:    "mixed",
			CostSavingsTarget:   1000,
			EnableFileSplitting: false,             // Disabled by default
			MaxFileChunkSize:    200 * 1024 * 1024, // 200MB chunks for split files
		}
	}
	// #1492: a fixed chunk size (create upload --chunk-size-mb, which resume
	// keeps) used to be carried here and read by nothing, so chunks were sized
	// adaptively whatever was asked for. It is the chunker's target, and its
	// floor too, so a target under the default 10 MB minimum isn't raised.
	// A copy, so the caller's ChunkingConfig isn't changed.
	if config.ChunkTargetSizeMB > 0 {
		c := *chunkingConfig
		c.TargetChunkSize = int64(config.ChunkTargetSizeMB) << 20
		if c.MinChunkSize == 0 {
			c.MinChunkSize = chunking.DefaultMinChunkSize
		}
		if c.TargetChunkSize < c.MinChunkSize {
			c.MinChunkSize = c.TargetChunkSize
		}
		chunkingConfig = &c
	}
	// Create base chunking strategy
	var strategy chunking.ChunkingStrategy
	strategy = chunking.NewAdaptiveChunkingStrategy(chunkingConfig)

	// Issue #164: Wrap strategy with TierAwareChunker if tier-aware chunking is enabled
	if config.TierChunkingStrategy == "tier-aware" && config.TierSelector != nil {
		bufferSize := chunkingConfig.TierGroupBufferSize
		if bufferSize <= 0 {
			bufferSize = 100000 // Default: 100k files per tier
		}
		strategy = chunking.NewTierAwareChunker(strategy, config.TierSelector, bufferSize)
	}

	// Phase 3.3: Initialize compressed-aware chunker if enabled
	// A fixed chunk size (#1492) overrides it: that chunker picks its own size.
	var compressedChunker *chunking.CompressedAwareChunker
	if config.UseCompressedAwareChunking && config.ChunkTargetSizeMB <= 0 {
		chunker, err := chunking.NewCompressedAwareChunker()
		if err != nil {
			return nil, fmt.Errorf("failed to create compressed-aware chunker: %w", err)
		}
		compressedChunker = chunker
	}

	// Issue #30: Initialize Magika detector if enabled
	var magikaDetector *detection.MagikaDetector
	if config.MagikaConfig != nil && config.MagikaConfig.Enabled {
		detector, err := detection.NewMagikaDetector(*config.MagikaConfig)
		if err != nil {
			// Log warning but don't fail - graceful degradation
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Magika initialization failed: %v\n", err)
			_, _ = fmt.Fprintf(termsafe.Stderr(), "Falling back to extension-based detection\n")
		} else {
			magikaDetector = detector
		}
	}

	s := &ScannerStage{
		config:            config,
		output:            output,
		strategy:          strategy,
		compressedChunker: compressedChunker,
		magikaDetector:    magikaDetector,
		includeSet:        newIncludeSet(config.IncludeOnlyFiles),
		stats: StageStats{
			Name: "scanner",
		},
		pipeline: pipeline, // Store reference for manifest tracking
	}
	if compressedChunker != nil {
		compressedChunker.SetOpener(s.openSample) // #1755
	}
	return s, nil
}

// openSample opens file for the compressed-aware chunker's estimate (#1755),
// as the archiver opens it: below the source root, following no link,
// refusing a FIFO, and only if it is the file the scan found. The estimator
// opened the path by name, so a link swapped in since the scan had its
// target sampled, and a FIFO held the scan.
func (s *ScannerStage) openSample(file chunking.File) (io.ReadCloser, error) {
	f, err := probeContainedSourceFile(s.sourceRoot(), file.Path, scannedID(file), s.sourceMounts())
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Name returns the stage name
func (s *ScannerStage) Name() string {
	return "scanner"
}

// Start starts the scanner stage
func (s *ScannerStage) Start(ctx context.Context) error {
	// Create child context from parent (inherits trace context for Issue #155)
	s.ctx, s.cancel = context.WithCancel(ctx)

	// Initialize worker pool with inherited context
	s.pool = NewWorkerPool(s.ctx, s.config.Workers)

	// Issue #34 Phase 4.1: Initialize batch processing pool (4 workers for parallel batching)
	s.batchWorkerPool = NewWorkerPool(s.ctx, 4)

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		// The single exit path (#1006). run returns only once every batch worker
		// has, because they send to s.output. It used to return on a walk error
		// without waiting, and its deferred close of the output raced their sends:
		// "panic: send on closed channel", which crashed the upload.
		err := s.run(s.ctx)

		// Record the error before closing the output, so a consumer that sees the
		// output close can already read it from Error().
		s.mu.Lock()
		s.runError = err
		s.mu.Unlock()
		close(s.output)
	}()
	return nil
}

// submitBatch hands a batch to the batch workers. The pool discards what its
// functions return, so a batch's error is recorded here; dropping it left the
// batch's files silently out of the upload.
func (s *ScannerStage) submitBatch(files []chunking.File, totalSize int64) error {
	return s.batchWorkerPool.Submit(func(ctx context.Context) error {
		if err := s.processBatch(ctx, files, totalSize); err != nil {
			s.mu.Lock()
			if s.batchErr == nil {
				s.batchErr = err
			}
			s.mu.Unlock()
		}
		return nil
	})
}

// batchError returns the first error a batch worker reported.
func (s *ScannerStage) batchError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.batchErr != nil {
		return fmt.Errorf("failed to process a batch of scanned files: %w", s.batchErr)
	}
	return nil
}

// Stop stops the scanner stage
func (s *ScannerStage) Stop() error {
	if s.cancel != nil {
		s.cancel()
	}
	if s.pool != nil {
		s.pool.Stop()
	}
	s.wg.Wait()
	return nil
}

// Process is not used for scanner (it's the source stage)
func (s *ScannerStage) Process(ctx context.Context, job *Job) error {
	return fmt.Errorf("scanner is a source stage and does not process jobs")
}

// Stats returns stage statistics
func (s *ScannerStage) Stats() StageStats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := s.stats
	stats.JobsProcessed = s.jobsProcessed.Load()
	stats.BytesProcessed = s.bytesProcessed.Load()
	stats.ActiveWorkers = s.pool.AvailableWorkers()

	return stats
}

// run executes the scanner logic with streaming file discovery. Every return
// waits for the batch workers first, and the caller closes the output (#1006).
func (s *ScannerStage) run(ctx context.Context) (err error) {
	startTime := time.Now()

	// Create stage span if tracing enabled (Issue #155)
	if s.pipeline != nil && s.pipeline.tracer != nil {
		tracer := s.pipeline.tracer.(*tracing.PipelineTracer)
		var stageSpan interface{} // trace.Span
		ctx, stageSpan = tracer.StartStageSpan(ctx, "scanner")
		defer func() {
			if span, ok := stageSpan.(interface{ End() }); ok {
				span.End()
			}
		}()
	}

	defer func() {
		// Issue #34 Phase 4.1: Wait for all batch processing jobs to complete.
		// #1006: on every path, including a walk error. The workers send to
		// s.output, which Start closes once this returns.
		s.batchWorkerPool.Wait()
		if err == nil {
			err = s.batchError()
		}

		s.mu.Lock()
		s.stats.TotalTime = time.Since(startTime)
		if s.stats.JobsProcessed > 0 {
			s.stats.AverageTime = s.stats.TotalTime / time.Duration(s.stats.JobsProcessed)
		}
		s.mu.Unlock()
	}()

	// #1003: a source path that isn't valid UTF-8 would corrupt every name under it.
	if !manifest.StorablePathName(s.config.RootPath) {
		return &manifest.NonUTF8PathsError{Root: s.config.RootPath}
	}

	// Stream files instead of loading all at once
	fileChan, errChan := s.streamFiles(ctx, s.config.RootPath)

	// Collect files in batches for chunking
	var batch []chunking.File
	var totalSize int64
	const batchSize = 1000 // Process 1000 files at a time
	// #1438: every file the walk found, for the resume state's totals.
	var scannedFiles, scannedBytes int64

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case file, ok := <-fileChan:
			if !ok {
				// #1005: the walk is over. Its error, if any, was sent to errChan
				// before fileChan closed, so this receive can't miss it. This loop used
				// to select on errChan alongside fileChan, and could take the closed
				// fileChan first and finish as if the walk had succeeded: the upload
				// exited 0 without the files after the failure point.
				werr := <-errChan
				// #1239: the walk found only entries it skips; nothing was batched.
				var nothing *manifest.NothingToUploadError
				if errors.As(werr, &nothing) {
					return werr
				}
				// #1003: names that aren't valid UTF-8 were left out, and the walk
				// went on, so every other file is still chunked and uploaded. The
				// error then fails the run, which writes no final manifest (#999).
				var badNames *manifest.NonUTF8PathsError
				if werr != nil && !errors.As(werr, &badNames) {
					return fmt.Errorf("failed to stream files: %w", werr)
				}
				s.pipeline.setScanTotals(scannedFiles, scannedBytes)
				// Issue #34 Phase 4.1: Submit final batch to pool
				if len(batch) > 0 {
					batchCopy := make([]chunking.File, len(batch))
					copy(batchCopy, batch)
					if err := s.submitBatch(batchCopy, totalSize); err != nil {
						return err
					}
				}
				return werr
			}

			batch = append(batch, file)
			totalSize += file.Size
			scannedFiles++
			scannedBytes += file.Size

			// Issue #34 Phase 4.1: Process batch when full (parallel submission)
			if len(batch) >= batchSize {
				// Create a copy of the batch for async processing
				batchCopy := make([]chunking.File, len(batch))
				copy(batchCopy, batch)

				// Submit to batch worker pool (non-blocking)
				if err := s.submitBatch(batchCopy, totalSize); err != nil {
					return err
				}

				batch = batch[:0] // Clear batch but keep capacity
				totalSize = 0
			}
		}
	}
}

// shouldExclude reports whether path is excluded by the configured patterns.
//
// Matching is relative to the scan root and per path segment (see
// matchesExcludePattern), so a directory pattern excludes everything beneath it. It
// previously compared only filepath.Base(path), which made subtree exclusion impossible
// (#710).
func (s *ScannerStage) shouldExclude(path, rootPath string) bool {
	if len(s.config.ExcludePatterns) == 0 {
		return false
	}
	relPath, err := filepath.Rel(rootPath, path)
	if err != nil {
		// Cannot place it relative to the root: fall back to the basename rather than
		// silently including something the operator asked to exclude.
		relPath = filepath.Base(path)
	}
	return manifest.MatchesExcludePattern(relPath, s.config.ExcludePatterns)
}

// newIncludeSet returns the include list as a set, or nil when the list is empty
// (no filter).
func newIncludeSet(include []string) map[string]struct{} {
	if len(include) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(include))
	for _, rel := range include {
		set[rel] = struct{}{}
	}
	return set
}

// shouldInclude checks if a file should be included based on IncludeOnlyFiles filter (Issue #148)
// Returns true if file should be included:
// - If IncludeOnlyFiles is empty, all files are included
// - If IncludeOnlyFiles is set, only files in the list are included
//
// The lookup is a set membership test, built once at construction (#1013).
func (s *ScannerStage) shouldInclude(path string, rootPath string) bool {
	// If no filter is set, include all files
	if s.includeSet == nil {
		return true
	}

	// Get relative path from root for comparison
	relPath, err := filepath.Rel(rootPath, path)
	if err != nil {
		// If we can't compute relative path, exclude it to be safe
		return false
	}

	_, ok := s.includeSet[relPath]
	return ok
}

// walkError decides what the walk does with a path it could not stat or read. It
// follows manifest.ScanLocalFilesExcluding, which computes the delta for sync, so
// the delta and the upload agree on which files exist (#1007). The walk used to
// fail on any error, before it looked at the exclusions:
//   - The source root itself is always an error.
//   - A path that vanished mid-walk is routine churn on a live filesystem and is
//     skipped. Failing the upload on it made unattended agents flaky.
//   - An excluded path is skipped; an excluded directory is pruned. Excluding an
//     unreadable directory (a NAS #recycle, say) is the remedy #705's error
//     suggests, and it used to pass the delta and then fail the upload.
//   - Anything else (permission denied, an I/O error) fails the walk, because the
//     source holds data the upload can't see.
func (s *ScannerStage) walkError(rootPath, path string, info os.FileInfo, err error) error {
	if path == rootPath {
		return err
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if s.shouldExclude(path, rootPath) {
		if info != nil && info.IsDir() {
			return filepath.SkipDir
		}
		return nil
	}
	return err
}

// trailError decides what the walk does with a path the scan's trail
// couldn't open, or read the identity of (#1732 review round 3), as walkError
// does with one Walk couldn't stat: the source root is always an error; one
// gone since the walk listed it, or a directory that no longer is one, is
// churn and skipped; one that is a link now is skipped as the scan skips a
// link; and anything else fails the walk. isDir says path was a directory.
func (s *ScannerStage) trailError(rootPath, path string, isDir bool, err error) error {
	if filepath.Clean(path) == filepath.Clean(rootPath) {
		return err
	}
	var skip error
	if isDir {
		skip = filepath.SkipDir
	}
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errNoLongerDir):
		return skip
	case errors.Is(err, errNowLink):
		s.skipSymlink(path, "symbolic link (not followed)")
		return skip
	}
	return fmt.Errorf("scan %q: %w", path, err)
}

// scanRelPath is path's slash-separated path relative to rootPath, the key a
// resume state records a file's access time by (#1825), or "" when path isn't
// below rootPath.
func scanRelPath(rootPath, path string) string {
	rel, err := filepath.Rel(rootPath, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(rel)
}

// skipSymlink counts the symbolic link at path the walk skips, naming it
// with reason while few have been (#1239).
func (s *ScannerStage) skipSymlink(path, reason string) {
	if n := s.skippedSymlinks.Add(1); n <= maxNamedNonRegular {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Skipping %q: %s\n", path, reason)
	}
}

// skipNonRegular counts the file at path, of mode, that the walk skips for
// not being a regular file, naming it while few have been (#1010).
func (s *ScannerStage) skipNonRegular(path string, mode os.FileMode) {
	if n := s.skippedNonRegular.Add(1); n <= maxNamedNonRegular {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Skipping %q: not a regular file (%s)\n", path, mode.Type())
	}
}

// skipRestoreTemp counts the file at path the walk leaves out for its name,
// that of a stopped restore's temporary file, and names it (#2660). Each is
// named, with no cap: a stopped restore leaves at most one for each file it
// was writing.
func (s *ScannerStage) skipRestoreTemp(path string) {
	s.skippedRestoreTemps.Add(1)
	_, _ = fmt.Fprint(termsafe.Stderr(), manifest.RestoreTempNote(path))
}

// maxNamedNonUTF8 caps how many names that aren't valid UTF-8 the scan prints one
// by one; the final error counts them all (#1003).
const maxNamedNonUTF8 = 20

// maxNamedNonRegular caps how many skipped symlinks, and how many skipped
// non-regular files, the scan names one by one before it only counts them
// (#1010, #1239).
const maxNamedNonRegular = manifest.MaxNamedSkipped

// SkippedNonRegular returns how many FIFOs, sockets and device nodes the scan
// skipped (#1010).
func (s *ScannerStage) SkippedNonRegular() int64 {
	return s.skippedNonRegular.Load()
}

// SkippedSymlinks returns how many symbolic links the scan skipped (#1239).
func (s *ScannerStage) SkippedSymlinks() int64 {
	return s.skippedSymlinks.Load()
}

// SkippedRestoreTemps returns how many regular files the scan left out for
// their names, those of a stopped restore's temporary files (#2660).
func (s *ScannerStage) SkippedRestoreTemps() int64 {
	return s.skippedRestoreTemps.Load()
}

// storedByScan reports whether the scan stores an entry of type mode: a regular
// file, so dotfiles and the files under .git or .cache are stored. Symlinks are
// not followed, and FIFOs, sockets and device nodes can't be archived (#1010,
// #1239). The operator's exclusions apply on top, in the walk, and so does the
// name of a stopped restore's temporary file (scanStores).
func storedByScan(mode fs.FileMode) bool {
	return mode.IsRegular()
}

// scanStores reports whether the scan stores an entry named name, a base
// name, of type mode: storedByScan, and not a stopped restore's temporary file
// (#2660). EstimateWorkload and the shard calculator's sampler decide with
// this rule, so their counts describe what the scan stores, and the sampler
// never opens a FIFO (#1283).
func scanStores(name string, mode fs.FileMode) bool {
	return storedByScan(mode) && !manifest.IsRestoreTempName(name)
}

// streamFiles streams files from the root path via a channel instead of loading all into memory
func (s *ScannerStage) streamFiles(ctx context.Context, rootPath string) (<-chan chunking.File, <-chan error) {
	fileChan := make(chan chunking.File, 100) // Buffer for 100 files
	errChan := make(chan error, 1)

	go func() {
		var nonUTF8 []string  // #1003: relative paths left out because of their names
		var emitted int64     // #1239: files sent on, to tell "all skipped" from empty
		var rootTarget string // #1359: where the root points, when it is a link
		trail := newScanTrail(rootPath, s.config.mounts)
		defer trail.close()
		// #2273: in a run, through the root the run holds, so a link swapped
		// in on the root's path doesn't redirect the walk's listings and
		// lstats either.
		err := walkSource(s.config.mounts, rootPath, func(path string, info os.FileInfo, err error) error {
			// #2297 review: every name the walk lists, excluded or not, before
			// anything is skipped. Round 2: on every callback. Walk calls back
			// once for a directory whose names it couldn't read, with its
			// info and the error, and once for a name it couldn't stat, with
			// no info: each was listed, so each is a name a pair can hold.
			if s.casePairs != nil && s.casePairs.See(path, info != nil && info.IsDir()) {
				s.keepsCase()
				s.casePairs = nil
			}
			if err != nil {
				return s.walkError(rootPath, path, info, err)
			}

			// Check context cancellation
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}

			// Skip directories. An excluded one is pruned, as the delta scan does
			// (#1007), so nothing under it is read.
			if info.IsDir() {
				if path != rootPath && s.shouldExclude(path, rootPath) {
					return filepath.SkipDir
				}
				// #1732 review round 3: opened, so its files' identities are
				// read in it rather than through their paths.
				if err := trail.enter(path); err != nil {
					return s.trailError(rootPath, path, true, err)
				}
				if s.visited != nil {
					s.visited(path)
				}
				return nil
			}

			// Check exclude patterns
			if s.shouldExclude(path, rootPath) {
				return nil
			}

			// Check include filter (Issue #148: Incremental sync)
			if !s.shouldInclude(path, rootPath) {
				return nil
			}

			// #1239: a symlink is not followed. It is skipped with a warning and
			// counted, as a FIFO is below; it used to be dropped without a word, so a
			// tree of symlinks uploaded nothing and reported success. Checked after
			// the exclusions and the include list, so an entry the operator left out
			// is not reported.
			if info.Mode()&os.ModeSymlink != 0 && !s.config.FollowSymlinks {
				// #1359: a root that is a link is named with where it points. upload
				// and sync resolve such a root before the scan; a caller that
				// doesn't gets here.
				reason := "symbolic link (not followed)"
				if path == rootPath {
					rootTarget = manifest.RootLinkTarget(path)
					reason = fmt.Sprintf("symbolic link to %s (not followed)", rootTarget)
				}
				s.skipSymlink(path, reason)
				return nil
			}

			// #1010: only a regular file can be archived; the delta scan has the same
			// rule (#693). A FIFO, socket or device node used to be chunked: opening a
			// FIFO blocks until a writer appears, which hung the upload, and a socket
			// can't be opened, which failed it. Each is skipped, with a warning, and
			// counted. A symlink only gets here with FollowSymlinks, which the open
			// enforces separately. #1283: storedByScan is the rule the estimate shares.
			if info.Mode()&os.ModeSymlink == 0 && !storedByScan(info.Mode()) {
				s.skipNonRegular(path, info.Mode())
				return nil
			}

			// #2660: a temporary file a stopped restore or download left in a
			// directory that is now a source isn't backed up: the exact name only
			// (manifest.IsRestoreTempName), named and counted, after the
			// exclusions and the include list as a skipped link is. The delta
			// scan has the same rule. A followed link isn't one.
			if info.Mode().IsRegular() && manifest.IsRestoreTempName(info.Name()) {
				s.skipRestoreTemp(path)
				return nil
			}

			// #1003: a name that isn't valid UTF-8 can't be stored in the manifest,
			// whose JSON would replace the invalid bytes: the file would upload but not
			// restore, and two such names could collapse to one. It is left out, named
			// here, and the walk goes on; the scan then fails (see run).
			if rel, relErr := filepath.Rel(rootPath, path); relErr == nil && !manifest.StorablePathName(rel) {
				nonUTF8 = append(nonUTF8, rel)
				if len(nonUTF8) <= maxNamedNonUTF8 {
					_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Not archiving %q: its name is not valid UTF-8 (see #1003)\n", rel)
				} else if len(nonUTF8) == maxNamedNonUTF8+1 {
					_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  More names that are not valid UTF-8; the final error counts them all\n")
				}
				return nil
			}

			// #1711 review: the file the scan found, which the archiver's open
			// must be (a rename over it isn't a link, and was read). #1732
			// review round 3: read in the directory the walk holds open, not
			// through the path Walk lstat'd, which a directory swapped for a
			// link redirects. Every file the scan emits has one. Round 4: and
			// its size and times, from the same stat, not Walk's.
			st, err := trail.identity(path)
			if err != nil {
				return s.trailError(rootPath, path, false, err)
			}
			if info.Mode().IsRegular() && !st.mode.IsRegular() {
				// Replaced since Walk's lstat: skipped as what it is now.
				if st.mode&os.ModeSymlink != 0 {
					s.skipSymlink(path, "symbolic link (not followed)")
				} else {
					s.skipNonRegular(path, st.mode)
				}
				return nil
			}
			atime, mtime, ctime := st.atime, st.mtime, st.ctime
			// #1825: a resume tiers a file its upload's first run scanned from
			// the access time that run tiered it by, which its local resume
			// state records: a read between the runs can have refreshed it.
			// #1835 review: only while it is the file the record was made of,
			// by its modification time, size and identity. #1539: a file
			// CargoShip read before the scan reached it (a sample of the shard
			// estimate) is tiered from its access time before that read, which
			// the read can have updated.
			rel := scanRelPath(rootPath, path)
			recorded, hasRecord := s.config.TierSelector.RecordedAccessTime(rel, mtime, st.size, st.id)
			if hasRecord {
				atime = recorded
			} else if prior, ok := s.config.TierSelector.PriorAccessTime(path); ok {
				atime = prior
			}
			s.pipeline.recordAccessTime(rel, atime, st)

			// Initialize metadata map
			metadata := map[string]string{sourceIDKey: st.id}

			// Store extended times in metadata (if available)
			if !atime.IsZero() {
				metadata["atime"] = atime.Format(time.RFC3339)
			}
			if !ctime.IsZero() {
				metadata["ctime"] = ctime.Format(time.RFC3339)
			}
			// #1516: a file the resumed upload already stored is grouped in the
			// class it was stored in, not by an access time its read can have
			// updated. #1955 review round 2: under youngest-file too, when it
			// has no record.
			if class, ok := s.storedTier(ctx, filepath.ToSlash(path), st.size, mtime, st.id, hasRecord); ok {
				metadata[chunking.StoredTierKey] = string(class)
			}

			// Stream file to channel (no slice accumulation!)
			select {
			case <-ctx.Done():
				return ctx.Err()
			// #1047: slash form, the form tar member names and the manifest's
			// paths take. The archiver names members after Path and the manifest
			// records it, so a Windows archive stored "C:\src\sub\a.txt", which
			// restores on Unix as one file with backslashes in its name. ToSlash
			// changes nothing on Unix, where a backslash is a name character, and
			// Windows APIs accept either separator.
			case fileChan <- chunking.File{
				Path:      filepath.ToSlash(path),
				Size:      st.size,
				ModTime:   mtime,
				Directory: filepath.ToSlash(filepath.Dir(path)),
				Metadata:  metadata,
			}:
				emitted++
			}

			if s.visited != nil {
				s.visited(path)
			}
			return nil
		})
		s.casePairs = nil // #2297 review round 2: the names it holds go with it
		if err == nil && len(nonUTF8) > 0 {
			err = &manifest.NonUTF8PathsError{Root: rootPath, Paths: nonUTF8}
		}
		symlinks, nonRegular := s.skippedSymlinks.Load(), s.skippedNonRegular.Load()
		if symlinks > maxNamedNonRegular {
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Skipped %d symbolic links in all (not followed)\n", symlinks)
		}
		if nonRegular > maxNamedNonRegular {
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Skipped %d files in all that are not regular files (FIFOs, sockets, devices)\n", nonRegular)
		}
		// #1239: entries were found and every one was skipped, so the upload would
		// store nothing. A failed scan writes no final manifest (#999). An empty
		// tree is not an error. #1818 review round 3: a full walk only. A walk
		// of IncludeOnlyFiles sees only the change set, so a skipped entry
		// there says nothing of the tree's other, regular files, and the
		// refusal said the tree "holds no regular files" when it did. The
		// incremental scan leaves entries that aren't regular files out of the
		// set (IncrementalScanner.NotRegular).
		// #2660 review: a stopped restore's temporary files, which the walk
		// leaves out, count as skipped entries too: a tree of nothing else
		// wrote a manifest of no files and exited 0.
		temps := s.skippedRestoreTemps.Load()
		if err == nil && emitted == 0 && symlinks+nonRegular+temps > 0 && s.includeSet == nil {
			err = &manifest.NothingToUploadError{Root: rootPath, Symlinks: symlinks, NonRegular: nonRegular,
				RestoreTemps: temps, RootTarget: rootTarget}
		}

		// #1005: the error goes out before either channel closes, and errChan closes
		// before fileChan, so a receiver that sees fileChan close finds the error
		// waiting in errChan. errChan is buffered, so the send never blocks.
		if err != nil {
			errChan <- err
		}
		close(errChan)
		close(fileChan)
	}()

	return fileChan, errChan
}

// assignGlobalChunkIDs rewrites batch-local chunk IDs (0..k-1) to a contiguous
// range of globally-unique IDs, reserved atomically so concurrently-processed
// batches never collide. This keeps every chunk's "chunk-{id}" S3 key unique and
// each FileEntry.ChunkID consistent with the job that carries it.
func (s *ScannerStage) assignGlobalChunkIDs(chunks []chunking.Chunk) {
	if len(chunks) == 0 {
		return
	}
	base := s.chunkIDSeq.Add(int64(len(chunks))) - int64(len(chunks))
	for i := range chunks {
		chunks[i].ID = int(base) + i
	}
}

// processBatch processes a batch of files into chunks
func (s *ScannerStage) processBatch(ctx context.Context, files []chunking.File, totalSize int64) error {
	// Issue #30: Run Magika batch detection if enabled
	if s.magikaDetector != nil {
		files = s.enrichWithMagika(ctx, files)
	}

	// Issue #108: Check for duplicates if deduplication is enabled
	uniqueFiles := files
	if s.pipeline != nil && s.pipeline.dedupEnabled {
		uniqueFiles = s.filterDuplicates(ctx, files)
		// #1627: a batch of duplicates alone leaves nothing to chunk, and
		// chunking nothing is an error ("no files to chunk"), which failed the
		// upload. filterDuplicates has recorded each of its files, as a
		// duplicate of a file an earlier batch holds.
		if len(uniqueFiles) == 0 {
			return nil
		}
	}

	var chunks []chunking.Chunk
	var err error

	// Phase 3.3: Use compressed-aware chunking if enabled
	if s.compressedChunker != nil {
		result, err := s.compressedChunker.CreateChunksWithMetadata(uniqueFiles)
		if err != nil {
			return fmt.Errorf("failed to create compressed-aware chunks: %w", err)
		}
		chunks = result.Chunks
		s.assignGlobalChunkIDs(chunks) // unique IDs/keys across concurrent batches

		// Log chunking decision
		termsafe.Printf("Phase 3.3: Created %d chunks with %dMB target (total: %.2f GB compressed)\n",
			len(chunks), result.OptimalChunkSizeMB,
			float64(result.TotalEstimatedCompressedSize)/(1024*1024*1024))

		// Calculate target compressed size per chunk (average)
		targetCompressedSize := int64(0)
		if len(result.ChunkMetadata) > 0 {
			targetCompressedSize = result.TotalEstimatedCompressedSize / int64(len(result.ChunkMetadata))
		}

		// Send chunks with target sizes
		for i := range chunks {
			chunk := chunks[i]

			// Use metadata for this specific chunk if available
			estimatedCompressed := chunk.TotalSize / 2 // Default: 50% compression
			if i < len(result.ChunkMetadata) {
				estimatedCompressed = result.ChunkMetadata[i].EstimatedCompressedSize
			}

			// Track files in manifest (Issue #97)
			// Issue #34 Phase 1.4: Use AddFileBatch to eliminate double-locking
			if s.pipeline != nil && s.pipeline.manifestBuilder != nil {
				builder := s.pipeline.manifestBuilder.(*manifest.Builder)

				// Build entries array without holding any locks
				entries := make([]manifest.FileEntry, 0, len(chunk.Files))
				for _, file := range chunk.Files {
					entries = append(entries, chunkFileEntry(file, chunk.ID))
				}

				// Add all entries at once (Builder.AddFileBatch handles locking internally)
				builder.AddFileBatch(entries)
			}

			select {
			case <-ctx.Done():
				return ctx.Err()
			case s.output <- &Job{
				ID:                   chunk.ID,
				Chunk:                chunk,
				TargetCompressedSize: targetCompressedSize, // Phase 3.3
				EstimatedCompressed:  estimatedCompressed,  // Phase 3.3
				StartTime:            time.Now(),
			}:
				s.jobsProcessed.Add(1)
				s.bytesProcessed.Add(chunk.TotalSize)
			}
		}
	} else {
		// Fallback: Use existing simple chunking strategy
		chunkSize, _ := s.strategy.CalculateOptimalChunkSize(
			totalSize,
			len(uniqueFiles),
			4*1024*1024*1024, // 4GB
			1000,             // 1000x cost savings
		)

		chunks, err = s.strategy.GroupFilesIntoChunks(uniqueFiles, chunkSize)
		if err != nil {
			return fmt.Errorf("failed to group files into chunks: %w", err)
		}
		s.assignGlobalChunkIDs(chunks) // unique IDs/keys across concurrent batches

		// Send chunks without target sizes
		for i := range chunks {
			chunk := chunks[i]

			// Track files in manifest (Issue #97)
			// Issue #34 Phase 1.4: Use AddFileBatch to eliminate double-locking
			if s.pipeline != nil && s.pipeline.manifestBuilder != nil {
				builder := s.pipeline.manifestBuilder.(*manifest.Builder)

				// Build entries array without holding any locks
				entries := make([]manifest.FileEntry, 0, len(chunk.Files))
				for _, file := range chunk.Files {
					entries = append(entries, chunkFileEntry(file, chunk.ID))
				}

				// Add all entries at once (Builder.AddFileBatch handles locking internally)
				builder.AddFileBatch(entries)
			}

			select {
			case <-ctx.Done():
				return ctx.Err()
			case s.output <- &Job{
				ID:        chunk.ID,
				Chunk:     chunk,
				StartTime: time.Now(),
			}:
				s.jobsProcessed.Add(1)
				s.bytesProcessed.Add(chunk.TotalSize)
			}
		}
	}

	return nil
}

// isObviousFileType checks if a file has an obvious type based on extension
// Issue #34 Phase 3.1: Pre-filter to skip expensive Magika detection for common types
func isObviousFileType(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))

	// Common obvious types that don't need AI detection (60-70% of typical files)
	obviousExtensions := map[string]bool{
		// Archives (always obvious)
		".zip": true, ".tar": true, ".gz": true, ".bz2": true, ".xz": true,
		".7z": true, ".rar": true, ".tgz": true, ".tbz2": true,

		// Images (obvious formats)
		".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".bmp": true,
		".svg": true, ".webp": true, ".ico": true, ".tiff": true, ".tif": true,

		// Video (obvious formats)
		".mp4": true, ".avi": true, ".mov": true, ".mkv": true, ".webm": true,
		".flv": true, ".wmv": true, ".m4v": true, ".mpg": true, ".mpeg": true,

		// Audio (obvious formats)
		".mp3": true, ".wav": true, ".flac": true, ".aac": true, ".ogg": true,
		".m4a": true, ".wma": true, ".opus": true,

		// Documents (common formats)
		".pdf": true, ".doc": true, ".docx": true, ".xls": true, ".xlsx": true,
		".ppt": true, ".pptx": true, ".odt": true, ".ods": true, ".odp": true,

		// Code/Text (obvious types)
		".txt": true, ".md": true, ".json": true, ".xml": true, ".yaml": true,
		".yml": true, ".csv": true, ".tsv": true, ".log": true, ".ini": true,
		".conf": true, ".cfg": true, ".properties": true,

		// Source code (programming languages)
		".go": true, ".py": true, ".js": true, ".ts": true, ".java": true,
		".c": true, ".cpp": true, ".h": true, ".hpp": true, ".rs": true,
		".rb": true, ".php": true, ".sh": true, ".bash": true, ".zsh": true,
		".pl": true, ".r": true, ".sql": true, ".html": true, ".css": true,
		".scss": true, ".sass": true, ".less": true, ".vue": true, ".jsx": true,
		".tsx": true, ".swift": true, ".kt": true, ".scala": true, ".clj": true,

		// Binaries/Executables (obvious)
		".exe": true, ".dll": true, ".so": true, ".dylib": true, ".app": true,
		".deb": true, ".rpm": true, ".dmg": true, ".pkg": true, ".msi": true,

		// Database files
		".db": true, ".sqlite": true, ".sqlite3": true, ".mdb": true,
	}

	return obviousExtensions[ext]
}

// enrichWithMagika enriches file metadata with Magika AI detections (Issue #30)
// Issue #34 Phase 3.1: Lazy detection - skip Magika for files with obvious types
func (s *ScannerStage) enrichWithMagika(ctx context.Context, files []chunking.File) []chunking.File {
	if s.magikaDetector == nil || !s.magikaDetector.IsAvailable() {
		return files
	}

	// Issue #34 Phase 3.1: Pre-filter - only run Magika on files with unknown/ambiguous types
	var needsDetection []chunking.File

	for _, file := range files {
		if isObviousFileType(file.Path) {
			// Skip Magika for obvious types (60-70% of files typically)
			continue
		}
		// #1755: magika opens each path it is given itself, by path. A file
		// the archiver's open refuses (a link or a FIFO swapped in since the
		// scan, or another file renamed over it) isn't handed to it: a FIFO
		// held the run until magika's timeout, and magika said the other
		// file's type. A swap after this check and before magika's own open
		// isn't caught; magika reports only a content type, never the bytes.
		if !s.stillScanned(file) {
			continue
		}
		needsDetection = append(needsDetection, file)
	}

	// If no files need detection, return early
	if len(needsDetection) == 0 {
		return files
	}

	// Extract paths for batch processing (only for files needing detection)
	paths := make([]string, len(needsDetection))
	for i, file := range needsDetection {
		paths[i] = file.Path
	}

	// Run Magika batch detection (only on subset)
	results, err := s.magikaDetector.DetectBatch(ctx, paths)
	if err != nil {
		// Log error but continue - non-fatal
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Magika detection failed: %v\n", err)
		return files
	}

	// Enrich file metadata with detection results
	for i := range files {
		if result, ok := results[files[i].Path]; ok &&
			result.Result.Status == "ok" &&
			result.Result.Value.Output.CTLabel != "" {
			if files[i].Metadata == nil {
				files[i].Metadata = make(map[string]string)
			}

			// Store Magika content type label
			files[i].Metadata["magika_type"] = result.Result.Value.Output.CTLabel

			// Store the MIME type when magika.use_mime_type asks (#1322: it was
			// stored whatever use_mime_type said)
			if s.config.MagikaConfig != nil && s.config.MagikaConfig.UseMimeType &&
				result.Result.Value.Output.MimeType != "" {
				files[i].Metadata["magika_mime"] = result.Result.Value.Output.MimeType
			}

			// Optionally store confidence score
			if s.magikaDetector != nil && s.config.MagikaConfig != nil && s.config.MagikaConfig.IncludeScores {
				files[i].Metadata["magika_score"] = fmt.Sprintf("%.2f", result.Result.Value.Output.Score)
			}
		}
	}

	return files
}

// sourceRoot is the directory the archiver confines its reads to
// (openContainedSourceFile): the upload's source path.
func (s *ScannerStage) sourceRoot() string {
	switch {
	case s.pipeline != nil && s.pipeline.config != nil:
		return s.pipeline.config.SourcePath
	case s.config != nil:
		return s.config.RootPath
	}
	return ""
}

// sourceMounts is the run's record of its SMB mounts, which a source file's
// identity is read on (openSource).
func (s *ScannerStage) sourceMounts() *smbMounts {
	if s.config == nil {
		return nil
	}
	return s.config.mounts
}

// stillScanned reports whether file opens as the archiver would open it now
// (#1755): below the source root, following no link, a regular file, and the
// file the scan found.
func (s *ScannerStage) stillScanned(file chunking.File) bool {
	f, err := probeContainedSourceFile(s.sourceRoot(), file.Path, scannedID(file), s.sourceMounts())
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// addToDedupIndex adds file to idx (#1755), read as the archiver reads it:
// below the source root, following no link and refusing a FIFO, and only if it
// is the file the scan found. By path, a link swapped in since the scan had its
// target hashed, so a file outside the tree, or an excluded one, could be
// recorded as a duplicate of a file in it: an oracle for its content. And a
// FIFO hung the scan. info is the opened file's, for the duplicate's mode.
func (s *ScannerStage) addToDedupIndex(idx *manifest.FileDeduplicationIndex, file chunking.File) (
	isDuplicate bool, location *manifest.FileLocation, info os.FileInfo, err error) {
	f, err := probeContainedSourceFile(s.sourceRoot(), file.Path, scannedID(file), s.sourceMounts())
	if err != nil {
		return false, nil, nil, err
	}
	defer func() { _ = f.Close() }()
	if info, err = f.Stat(); err != nil {
		return false, nil, nil, fmt.Errorf("stat %s: %w", file.Path, err)
	}
	isDuplicate, location, err = idx.AddOpenedFile(f, file.Path, -1, -1, "")
	return isDuplicate, location, info, err
}

// Error returns any error that occurred during scanning
func (s *ScannerStage) Error() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.runError
}

// filterDuplicates checks files against the deduplication index and filters out duplicates (Issue #108)
// Returns only unique files that should be uploaded. Duplicate files are tracked in the manifest.
//
// Note: This is called during scanning, before we know the actual shard/chunk locations.
// The dedupIndex tracks hashes and will be updated with actual locations after upload.
func (s *ScannerStage) filterDuplicates(ctx context.Context, files []chunking.File) []chunking.File {
	if s.pipeline == nil || s.pipeline.dedupIndex == nil {
		return files
	}

	dedupIndex := s.pipeline.dedupIndex.(*manifest.FileDeduplicationIndex)
	var manifestBuilder *manifest.Builder
	if s.pipeline.manifestBuilder != nil {
		manifestBuilder = s.pipeline.manifestBuilder.(*manifest.Builder)
	}

	uniqueFiles := make([]chunking.File, 0, len(files))
	// #2310: a file stored as itself isn't a copy, though the resumed
	// upload's interrupted run recorded it as one: its entry is replaced, so
	// the uploader binds the file's own (Builder.ReplaceDuplicate).
	notACopy := func(file chunking.File) {
		if manifestBuilder != nil {
			manifestBuilder.ReplaceDuplicate(chunkFileEntry(file, -1))
		}
	}

	for _, file := range files {
		// Check if file with this content hash already exists
		// Use placeholder location since we don't know actual location yet
		isDuplicate, location, info, err := s.addToDedupIndex(dedupIndex, file)

		if err != nil {
			// Error computing hash - treat as unique and upload anyway
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Deduplication hash error for %s: %v (uploading anyway)\n", file.Path, err)
			uniqueFiles = append(uniqueFiles, file)
			notACopy(file)
			continue
		}

		if isDuplicate && location != nil {
			// File is a duplicate of an already-processed file
			// Add to manifest with dedup reference, but don't upload
			if manifestBuilder != nil {
				// #2309: its size and modification time as it was hashed, as
				// the archiver records a file as it was read (#910). The
				// scan's described a file that became this copy since, which
				// restore, matching a copy's bytes by its size, didn't find.
				entry := manifest.FileEntry{
					Path:            file.Path,
					Size:            info.Size(),
					ModTime:         info.ModTime(),
					ChunkID:         location.ChunkID,
					ShardID:         location.ShardID,
					S3Key:           location.S3Key,
					IsDuplicate:     true,
					DuplicateOfHash: location.Hash,
					OriginalChunkID: location.ChunkID,
					OriginalShardID: location.ShardID,
					OriginalS3Key:   location.S3Key,
					Checksum:        location.Hash,
				}
				// #1431: the duplicate's own mode. It has no tar member, so
				// restore gave it the original's: a 0600 duplicate of a 0644
				// file restored 0644. #1755: from the file hashed, not a stat
				// by path.
				mode := manifest.UnixModeBits(info.Mode())
				entry.Mode = &mode
				// #2310: in place of an entry a resumed upload preloaded. The
				// file is a copy now, which isn't stored, so nothing else
				// replaces the stored entry, with its old bytes.
				manifestBuilder.ReplaceFile(entry)
			}

			// Skip adding to uniqueFiles - don't upload duplicates
			continue
		}

		// File is unique (first time seeing this content hash)
		// Add to list for upload - dedupIndex will be updated with actual location after upload
		uniqueFiles = append(uniqueFiles, file)
		notACopy(file)

		// Store hash in file metadata for later location updates
		if file.Metadata == nil {
			file.Metadata = make(map[string]string)
		}
		if location != nil {
			file.Metadata["content_hash"] = location.Hash
		}
	}

	// Log deduplication stats
	duplicateCount := len(files) - len(uniqueFiles)
	if duplicateCount > 0 {
		dedupRatio := dedupIndex.DeduplicationRatio()
		termsafe.Printf("🔍 Deduplication: %d/%d files are duplicates (%.1f%% space saved)\n",
			duplicateCount, len(files), dedupRatio*100)
	}

	return uniqueFiles
}

// chunkFileEntry is the manifest entry the scan records for a file packed into
// chunk chunkID. The uploader fills in ShardID and S3Key once the chunk is stored.
// The part fields matter for split files: an entry is keyed by path and part, both
// when deduplicating and when the uploader binds a chunk's files (#904).
func chunkFileEntry(file chunking.File, chunkID int) manifest.FileEntry {
	return manifest.FileEntry{
		Path:       file.Path,
		Size:       file.Size,
		ModTime:    file.ModTime,
		ChunkID:    chunkID,
		ShardID:    -1, // determined by the archiver
		Offset:     file.Offset,
		Length:     file.Length,
		PartIndex:  file.PartIndex,
		TotalParts: file.TotalParts,
	}
}
