package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/scttfrdmn/cargoship/internal/changetime"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/compression"
	"github.com/scttfrdmn/cargoship/pkg/ioutils"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// countingWriter counts the bytes written through it, forwarding to w. It is the
// byte-offset source for the format-2.1 frame index (#436): one instance wraps
// the tar stream (uncompressed offsets), another wraps the pipe (compressed
// offsets). When h is set (the compressed side), it also hashes the bytes so the
// framer can record a per-frame content checksum (#439). Only the single archive
// goroutine writes through it, so it needs no locking.
type countingWriter struct {
	w io.Writer
	n int64
	h hash.Hash // optional: per-frame content hash of the compressed bytes (#439)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	if c.h != nil {
		_, _ = c.h.Write(p[:n])
	}
	return n, err
}

// framer cuts a chunk's zstd stream into independently-decodable frames, at a
// file boundary or mid-file once a frame fills (#502), and records the frame
// index + per-file offsets for format-2.1 random access (#436). It is active
// only when compression is on and frameSize > 0; otherwise every method is a
// no-op and the chunk is written as a single frame — byte-for-byte the pre-2.1
// layout.
//
// Wrapping order is tw → cwU → encoder → cwC → pw: cwU counts the uncompressed
// tar position (file data offsets, frame uncompressed spans) and cwC counts the
// compressed position in the object (frame byte ranges for ranged GETs).
type framer struct {
	tw          *tar.Writer
	encoder     *zstd.Encoder
	cwU, cwC    *countingWriter
	frameSize   int64
	frameStartU int64
	frameStartC int64
	frames      []manifest.FrameEntry
}

func (f *framer) active() bool { return f != nil && f.encoder != nil && f.frameSize > 0 }

// recordOffset captures a file's data start (the uncompressed tar position right
// after its header) so the reader can locate it without a tar walk. Recorded for
// EVERY chunk — framed OR plain .tar (#492) — because a plain chunk is served by a
// direct range GET at this offset (no decompression, no frame index). Requires
// only the uncompressed counter (cwU), not an active framer. Call immediately
// after tw.WriteHeader returns.
func (f *framer) recordOffset(job *Job, file chunking.File) {
	if f == nil || f.cwU == nil || job == nil {
		return
	}
	job.SetFileArchiveOffset(fileChecksumKey(file), f.cwU.n)
}

// maybeCut ends the current frame and starts a new one when the accumulated
// uncompressed bytes reach frameSize. Call at a file boundary (after the file's
// data is written): it flushes the tar writer first so the finished file's
// padding lands in this frame. A file of any size may still span frames,
// where maybeCutMidFile cut while it was written (#3140).
func (f *framer) maybeCut() error {
	if !f.active() || f.cwU.n-f.frameStartU < f.frameSize {
		return nil
	}
	if err := f.tw.Flush(); err != nil { // push the finished file's padding into the encoder
		return fmt.Errorf("flush tar before frame cut: %w", err)
	}
	return f.cutFrame()
}

// maybeCutMidFile ends the current frame mid-tar-entry when it reaches frameSize,
// so a single large file spans many independently-decodable frames instead of one
// unseekable multi-GB frame (#502). Unlike maybeCut it does NOT flush the tar
// writer — the entry is still being written, and a zstd frame boundary need not
// align with a tar block. The file bytes written so far are already in the
// encoder, so closing it ends a complete, valid frame; the reader locates a byte
// range via the frame index's uncompressed offsets.
func (f *framer) maybeCutMidFile() error {
	if !f.active() || f.cwU.n-f.frameStartU < f.frameSize {
		return nil
	}
	return f.cutFrame()
}

// cutFrame closes the current zstd frame (writing its epilogue into cwC→pw),
// records it, and resets the encoder to begin the next independent frame on the
// same pipe. Callers gate on frameSize and decide whether to flush the tar writer
// first (only maybeCut does, at a file boundary).
func (f *framer) cutFrame() error {
	if err := f.encoder.Close(); err != nil {
		return fmt.Errorf("close zstd frame: %w", err)
	}
	f.appendFrame()
	f.encoder.Reset(f.cwC)
	return nil
}

// finalize records the trailing frame. Call after the deferred tw.Close() and
// encoder.Close() have run, so the counters reflect the whole stream.
func (f *framer) finalize() {
	if !f.active() {
		return
	}
	f.appendFrame()
}

// appendFrame records the current frame (the span since the last cut) and, when
// the compressed-side hasher is present, its per-frame content checksum (#439),
// then advances the frame-start marks and resets the hasher for the next frame.
// The compressed-frame bytes are complete in cwC at every call site (after an
// encoder.Close), so the sum covers exactly the bytes a ranged GET returns.
func (f *framer) appendFrame() {
	sum := ""
	if f.cwC.h != nil {
		sum = hex.EncodeToString(f.cwC.h.Sum(nil))
		f.cwC.h.Reset()
	}
	f.frames = append(f.frames, manifest.FrameEntry{
		CompressedOffset:   f.frameStartC,
		CompressedSize:     f.cwC.n - f.frameStartC,
		UncompressedOffset: f.frameStartU,
		UncompressedSize:   f.cwU.n - f.frameStartU,
		Checksum:           sum,
	})
	f.frameStartC = f.cwC.n
	f.frameStartU = f.cwU.n
}

// EncoderPool manages a pool of reusable zstd encoders
// Phase 5 Redux: Eliminates expensive encoder creation overhead
// Issue #105: Supports multiple compression levels for content-aware compression
type EncoderPool struct {
	encoders chan *zstd.Encoder
	size     int
	level    compression.Level // Issue #105: Track compression level for this pool
}

// NewEncoderPool creates a new encoder pool with pre-created encoders at specified level
func NewEncoderPool(size int, level compression.Level) (*EncoderPool, error) {
	pool := &EncoderPool{
		encoders: make(chan *zstd.Encoder, size),
		size:     size,
		level:    level,
	}

	// Convert compression.Level to zstd.EncoderLevel
	zstdLevel := convertToZstdLevel(level)

	// Pre-create all encoders at specified level
	for i := 0; i < size; i++ {
		encoder, err := zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstdLevel),
			zstd.WithEncoderConcurrency(runtime.NumCPU()),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create encoder %d at level %d: %w", i, level, err)
		}
		pool.encoders <- encoder
	}

	return pool, nil
}

// convertToZstdLevel converts compression.Level to zstd.EncoderLevel (Issue #105)
//
// The four explicit cases are the content-aware tiers from #105 and are kept
// verbatim: note that 9 maps to SpeedBestCompression, which is NOT what
// zstd.EncoderLevelFromZstd(9) returns (it yields SpeedBetterCompression, since
// its bands are <3 / 3-5 / 6-9 / 10+). Delegating all levels to the library
// would silently weaken source-code compression, so only levels outside the
// tier set — reachable via an explicit --compression-level override (#316) —
// fall through to the library's banding. That is still lossy by nature: zstd
// exposes just four discrete levels here, so e.g. 12 and 22 behave
// identically. Levels 18 and up stay at SpeedBestCompression (#3086):
// klauspost/compress 1.21.0 bands them to its SpeedUltraCompression, 5-40
// times slower and about 100 MB for each concurrent encoder, which would
// change what a level a user chose costs.
func convertToZstdLevel(level compression.Level) zstd.EncoderLevel {
	switch level {
	case 1: // LevelFastest - images, video, audio, archives
		return zstd.SpeedFastest
	case 3: // LevelFast - binary executables
		return zstd.SpeedDefault
	case 6: // Custom - documents, text
		return zstd.SpeedBetterCompression
	case 9: // LevelBest - source code
		return zstd.SpeedBestCompression
	}
	if l := zstd.EncoderLevelFromZstd(int(level)); l < zstd.SpeedBestCompression {
		return l
	}
	return zstd.SpeedBestCompression // #3086: never ultra
}

// EffectiveZstdTier names the zstd tier a numeric compression level actually
// maps to ("fastest", "default", "better", "best").
//
// Callers use this to report the effective setting rather than echoing the
// requested number: zstd has only four tiers, so accepting 1-22 and printing
// the raw value back would overstate how much control the number carries.
func EffectiveZstdTier(level int) string {
	return convertToZstdLevel(compression.Level(level)).String()
}

// Get retrieves an encoder from the pool (blocks if none available)
func (p *EncoderPool) Get() *zstd.Encoder {
	return <-p.encoders
}

// Put returns an encoder to the pool for reuse
func (p *EncoderPool) Put(encoder *zstd.Encoder) {
	// Reset encoder state for reuse (this is cheap)
	// Don't close the encoder, just return it to pool
	p.encoders <- encoder
}

// Close closes all encoders in the pool
func (p *EncoderPool) Close() error {
	// Don't close the channel - just drain and close encoders
	// This prevents "send on closed channel" panics from late Put() calls
	for i := 0; i < p.size; i++ {
		select {
		case encoder := <-p.encoders:
			if err := encoder.Close(); err != nil {
				return err
			}
		default:
			// Encoder still in use by worker - skip it
			// It will be closed when worker returns it
		}
	}
	return nil
}

// ArchiverStage creates streaming tar.zst archives
type ArchiverStage struct {
	config              *ArchiverConfig
	input               <-chan *Job
	output              chan<- *Job
	pool                *WorkerPool
	ctx                 context.Context
	cancel              context.CancelFunc
	wg                  sync.WaitGroup
	mu                  sync.RWMutex
	stats               StageStats
	compressionDetector *CompressionDetector

	// Phase 5: Shared mmap cache for split files (one mmap per file, shared across all parts)
	// Issue #34 Phase 2.1: LRU cache with 1000 FD limit to prevent file descriptor exhaustion
	mmapCache *mmapLRUCache

	// Phase 5 Redux + Issue #105: Multi-level encoder pools for content-aware compression
	// Map of compression level → encoder pool (e.g., level 1, 3, 6, 9)
	encoderPools map[compression.Level]*EncoderPool

	// Issue #105: Content-aware compressor for determining optimal compression per chunk
	contentAwareCompressor *compression.ContentAwareCompressor

	// Issue #34 Phase 1.1: BufferedPipe pool for memory leak fix
	// Reduces memory from 64GB (1000 × 64MB) to 2GB (32 × 64MB)
	pipePool *BufferedPipePool

	// Phase 3.2: Multi-output support for eliminating router bottleneck
	outputs           map[string]chan<- *Job // nil = single-output mode (Phase 2)
	shardCount        int                    // Number of shards (0 = single-output)
	shardDistribution map[string]*int64      // map[shardName]jobCount for load balancing analysis
	shardAssigner     *shardAssigner         // #316: implements --shard-strategy

	// Phase 3.3: Archive padding for uniform compressed chunk sizes
	padder *chunking.ArchivePadder // Archive padder for adding zero-byte padding

	// warnedSize holds the paths warnChangedSize has warned of (#1820).
	warnedSize sync.Map

	// readHook, when set, wraps the reader a source file's bytes are read
	// through, so a test can rewrite the file mid-read (#2200, #1766).
	readHook func(path string, r io.Reader) io.Reader

	// Atomic counters
	jobsProcessed        atomic.Int64
	jobsFailed           atomic.Int64
	bytesProcessed       atomic.Int64
	filesSkipped         atomic.Int64 // Files skipped due to pre-compression
	compressionTimeSaved atomic.Int64 // Estimated time saved (nanoseconds)
	paddingBytesAdded    atomic.Int64 // Total padding bytes added (Phase 3.3)
}

// createEncoderPools creates encoder pools for the content-aware compression
// levels (Issue #105), plus a pool for an explicit override level (#316).
//
// override is 0 when no --compression-level was given. A non-zero override
// outside the {1,3,6,9} tier set gets its own pool so it is honored exactly;
// without this it would hit the fallback path in Process and silently compress
// at level 3 instead — the same accepted-but-ignored bug #316 exists to fix.
func createEncoderPools(poolSize int, override compression.Level) (map[compression.Level]*EncoderPool, error) {
	encoderPools := make(map[compression.Level]*EncoderPool)
	levels := []compression.Level{1, 3, 6, 9} // LevelFastest, LevelFast, documents, LevelBest
	if override != 0 {
		levels = append(levels, override)
	}

	for _, level := range levels {
		if _, exists := encoderPools[level]; exists {
			continue // override coincides with a tier level
		}
		pool, err := NewEncoderPool(poolSize, level)
		if err != nil {
			return nil, fmt.Errorf("failed to create encoder pool for level %d: %w", level, err)
		}
		encoderPools[level] = pool
	}

	return encoderPools, nil
}

// NewArchiverStage creates a new archiver stage (single-output mode for Phase 2)
func NewArchiverStage(config *ArchiverConfig, input <-chan *Job, output chan<- *Job) (*ArchiverStage, error) {
	if config == nil {
		return nil, fmt.Errorf("archiver config cannot be nil")
	}
	if config.mounts == nil { // #1732 review round 7, as NewScannerStage
		config.mounts = newSMBMounts()
	}

	// Issue #105: Create multi-level encoder pools for content-aware compression
	// Pool size = 2× workers to prevent blocking (8 workers × 2 = 16 encoders per level)
	// #316: plus a pool for an explicit --compression-level override, if given.
	encoderPools, err := createEncoderPools(config.Workers*2, compression.Level(config.CompressionLevel))
	if err != nil {
		return nil, fmt.Errorf("failed to create encoder pools: %w", err)
	}

	// Issue #34 Phase 1.1: Create BufferedPipe pool (32 pipes, 64MB each = 2GB total)
	// This prevents 64GB memory leak when processing 1000 chunks
	pipePool := NewBufferedPipePool(32, pipeBufferSize, pipeChunkSize)

	// Issue #34 Phase 2.1: Create mmap LRU cache with 1000 FD limit
	// Prevents file descriptor exhaustion on large datasets (100k+ files)
	mmapCache := newMmapLRUCache(1000)

	// Phase 3.3: Initialize archive padder if enabled
	var padder *chunking.ArchivePadder
	if config.EnablePadding {
		padder = chunking.NewArchivePadderWithConfig(config.UseLowEntropyPadding)
	}

	// Issue #105: Initialize content-aware compressor
	contentAwareCompressor := compression.NewContentAwareCompressor(nil) // Uses default config

	// #316: single-output mode still stamps a shard into each S3 key, so it
	// needs an assigner too. ShardCount 0 means the historical 8-shard default.
	keyShardCount := config.ShardCount
	if keyShardCount == 0 {
		keyShardCount = 8
	}
	assigner, err := newShardAssigner(config.ShardStrategy, keyShardCount)
	if err != nil {
		return nil, fmt.Errorf("failed to create shard assigner: %w", err)
	}

	return &ArchiverStage{
		config:                 config,
		input:                  input,
		output:                 output,
		shardAssigner:          assigner,
		compressionDetector:    NewCompressionDetector(),
		encoderPools:           encoderPools,
		contentAwareCompressor: contentAwareCompressor,
		pipePool:               pipePool,
		mmapCache:              mmapCache,
		padder:                 padder,
		stats: StageStats{
			Name: "archiver",
		},
	}, nil
}

// NewArchiverStageWithSharding creates a new archiver stage with multi-output sharding (Phase 3.2)
// This eliminates the router bottleneck by sharding directly at archiver level
func NewArchiverStageWithSharding(config *ArchiverConfig, input <-chan *Job, outputs map[string]chan<- *Job, shardCount int) (*ArchiverStage, error) {
	if config == nil {
		return nil, fmt.Errorf("archiver config cannot be nil")
	}
	if config.mounts == nil { // #1732 review round 7, as NewScannerStage
		config.mounts = newSMBMounts()
	}
	if len(outputs) == 0 {
		return nil, fmt.Errorf("outputs map cannot be empty in sharding mode")
	}
	if shardCount <= 0 {
		return nil, fmt.Errorf("shard count must be positive, got %d", shardCount)
	}

	// Issue #105: Create multi-level encoder pools for content-aware compression
	// Pool size = 2× workers to prevent blocking (8 workers × 2 = 16 encoders per level)
	// #316: plus a pool for an explicit --compression-level override, if given.
	encoderPools, err := createEncoderPools(config.Workers*2, compression.Level(config.CompressionLevel))
	if err != nil {
		return nil, fmt.Errorf("failed to create encoder pools: %w", err)
	}

	// Issue #34 Phase 1.1: Create BufferedPipe pool (32 pipes, 64MB each = 2GB total)
	pipePool := NewBufferedPipePool(32, pipeBufferSize, pipeChunkSize)

	// Issue #34 Phase 2.1: Create mmap LRU cache with 1000 FD limit
	mmapCache := newMmapLRUCache(1000)

	// Initialize shard distribution tracking
	shardDist := make(map[string]*int64)
	for shardName := range outputs {
		var count int64
		shardDist[shardName] = &count
	}

	// #316: build the chunk→shard assigner named by --shard-strategy.
	assigner, err := newShardAssigner(config.ShardStrategy, shardCount)
	if err != nil {
		return nil, fmt.Errorf("failed to create shard assigner: %w", err)
	}

	// Phase 3.3: Initialize archive padder if enabled
	var padder *chunking.ArchivePadder
	if config.EnablePadding {
		padder = chunking.NewArchivePadderWithConfig(config.UseLowEntropyPadding)
	}

	// Issue #105: Initialize content-aware compressor
	contentAwareCompressor := compression.NewContentAwareCompressor(nil) // Uses default config

	return &ArchiverStage{
		config:                 config,
		input:                  input,
		outputs:                outputs,
		shardCount:             shardCount,
		shardDistribution:      shardDist,
		shardAssigner:          assigner,
		compressionDetector:    NewCompressionDetector(),
		encoderPools:           encoderPools,
		contentAwareCompressor: contentAwareCompressor,
		pipePool:               pipePool,
		mmapCache:              mmapCache,
		padder:                 padder,
		stats: StageStats{
			Name: "archiver",
		},
	}, nil
}

// Name returns the stage name
func (s *ArchiverStage) Name() string {
	return "archiver"
}

// selectOutput determines which output channel to use for a job (Phase 3.2)
// This eliminates single-threaded router by sharding at archiver level
func (s *ArchiverStage) selectOutput(job *Job) chan<- *Job {
	// Single-output mode (Phase 2, Phase 3.1 with router)
	if s.outputs == nil {
		return s.output
	}

	// Multi-output mode (Phase 3.2): assign per --shard-strategy (#316).
	// Before #316 this was always chunk.ID % shardCount; that behavior is now
	// the round-robin strategy, which remains the default.
	shardID := s.shardAssigner.assign(&job.Chunk)
	shardName := fmt.Sprintf("shard-%d", shardID)

	// Track shard distribution for load balancing analysis
	if counter, exists := s.shardDistribution[shardName]; exists {
		atomic.AddInt64(counter, 1)
	}

	return s.outputs[shardName]
}

// Start starts the archiver stage
func (s *ArchiverStage) Start(ctx context.Context) error {
	// Create child context from parent (inherits trace context for Issue #155)
	s.ctx, s.cancel = context.WithCancel(ctx)

	// Initialize worker pool with inherited context
	s.pool = NewWorkerPool(s.ctx, s.config.Workers)

	// Start worker goroutines
	for i := 0; i < s.config.Workers; i++ {
		s.wg.Add(1)
		go s.worker(s.ctx)
	}

	// Goroutine to close output when all workers done
	go func() {
		s.wg.Wait()

		// Phase 3.2: Close appropriate outputs
		if s.outputs != nil {
			// Multi-output mode: close all per-prefix channels
			for _, output := range s.outputs {
				close(output)
			}
		} else {
			// Single-output mode
			close(s.output)
		}
	}()

	return nil
}

// Stop stops the archiver stage
func (s *ArchiverStage) Stop() error {
	if s.cancel != nil {
		s.cancel()
	}
	if s.pool != nil {
		s.pool.Stop()
	}
	s.wg.Wait()

	// Phase 5: Clean up mmap cache
	// Issue #34 Phase 2.1: Clear LRU cache (closes all file descriptors)
	s.mmapCache.Clear()

	// Issue #105: Cleanup all encoder pools
	for _, pool := range s.encoderPools {
		if pool != nil {
			_ = pool.Close()
		}
	}

	return nil
}

// getMmapReader gets or creates a memory-mapped reader for a file (Phase 5)
// Returns the reader, the mapped file and true if mmap was used, or nils and
// false if the file is too small. The caller stats the file around its read
// (#2200), and releases the reader.
// Issue #34 Phase 2.1: Now uses LRU cache with automatic eviction
func (s *ArchiverStage) getMmapReader(ctx context.Context, path, scanned string) (*ioutils.MmapReader, *os.File, bool, error) {
	// Try to load from cache first
	if reader, file, ok := s.mmapCache.Get(path); ok {
		return reader, file, true, nil
	}

	// Open through a root anchored at the source dir (CSH-SEC-001): a path
	// swapped to a symlink after scanning can't redirect the read outside the tree.
	file, err := openContainedSourceFile(ctx, s.config.SourcePath, path, scanned, s.config.mounts)
	if err != nil {
		return nil, nil, false, err
	}

	// Check if file is suitable for mmap
	if !ioutils.MmapSupported(file) {
		_ = file.Close()
		return nil, nil, false, nil // Too small or not regular file
	}

	// Create mmap reader
	reader, err := ioutils.NewMmapReader(file)
	if err != nil {
		_ = file.Close()
		return nil, nil, false, err
	}

	// Store in cache (handles LRU eviction if needed)
	s.mmapCache.Put(path, reader, file)

	return reader, file, true, nil
}

// readContainedFile reads a whole source file through openContainedSourceFile,
// and returns its contents and the opened file's info (CSH-SEC-001, #1010).
func (s *ArchiverStage) readContainedFile(ctx context.Context, path, scanned string) ([]byte, os.FileInfo, error) {
	f, err := openContainedSourceFile(ctx, s.config.SourcePath, path, scanned, s.config.mounts)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := changetime.Stat(f) // #2418: with its change time on Windows too
	if err != nil {
		return nil, nil, err
	}
	// Sized from the open file, as os.ReadFile does; ReadAll grows the buffer if
	// the file has grown since.
	buf := bytes.NewBuffer(make([]byte, 0, info.Size()+bytes.MinRead))
	if _, err := buf.ReadFrom(s.hookRead(path, f)); err != nil {
		return nil, nil, err
	}
	if err := checkUnchanged(path, f, info); err != nil { // #2200
		return nil, nil, err
	}
	return buf.Bytes(), info, nil
}

// maxArchiveReads bounds the reads of a whole file that changes while the
// parallel path reads it (#2200).
const maxArchiveReads = 3

// readUnchangedFile is readContainedFile for a whole file, read again while it
// changes during the read, up to maxArchiveReads times in all (#2200). The
// parallel path holds a file's bytes in memory until it writes them to the
// tar, so it can take another read; the streaming path can't (see
// addFileToArchiveWithMetadata). Each read opens the file afresh, so it is
// checked against the scan's identity again (#1711).
func (s *ArchiverStage) readUnchangedFile(ctx context.Context, path, scanned string) ([]byte, os.FileInfo, error) {
	for reads := 1; ; reads++ {
		data, info, err := s.readContainedFile(ctx, path, scanned)
		var changed *changedWhileReadError
		if !errors.As(err, &changed) {
			return data, info, err
		}
		if reads == maxArchiveReads {
			changed.reads = reads
			return nil, nil, changed
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
}

// changedWhileReadError reports a source file that changed while the archiver
// read it (#2200): a stat of the open file after the read differs from the one
// before it, which the tar header and the manifest describe the bytes by.
type changedWhileReadError struct {
	path          string
	before, after os.FileInfo
	reads         int // set when the file was read more than once
}

func (e *changedWhileReadError) Error() string {
	each := ""
	if e.reads > 1 {
		each = fmt.Sprintf(", on each of its %d reads", e.reads)
	}
	return fmt.Sprintf("%s changed while it was being archived%s (%s, became %s); upload it again",
		e.path, each, describeStat(e.before), describeStat(e.after))
}

// describeStat is info's size and times, as changedWhileReadError says them.
func describeStat(info os.FileInfo) string {
	s := fmt.Sprintf("%d bytes, modified %s", info.Size(), info.ModTime().Format(time.RFC3339Nano))
	if c := statusChangeTime(info); !c.IsZero() {
		s += ", status changed " + c.Format(time.RFC3339Nano)
	}
	return s
}

// checkUnchanged stats f, a source file just read, and returns a
// *changedWhileReadError when it differs from before, its stat from before the
// read, in size, modification time or status change time (#2200; on Windows
// since #2418, but on a volume that keeps none). Both stats are
// changetime.Stat's, which carries it on Windows. A file rewritten in place while it was read, as a database or a VM
// image is, otherwise had its torn bytes stored, recorded with the old
// modification time and, with per-file checksums, the torn bytes' checksum, so
// `verify --deep` passed it. Direct mode checks its PUTs the same way (#1015),
// and GNU tar its reads ("file changed as we read it"). A change finer than
// the file system's time granularity can go unseen.
func checkUnchanged(path string, f *os.File, before os.FileInfo) error {
	after, err := changetime.Stat(f)
	if err != nil {
		return fmt.Errorf("stat %s after reading it: %w", path, err)
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) ||
		!statusChangeTime(after).Equal(statusChangeTime(before)) {
		return &changedWhileReadError{path: path, before: before, after: after}
	}
	return nil
}

// hookRead is r, wrapped by readHook when a test set it.
func (s *ArchiverStage) hookRead(path string, r io.Reader) io.Reader {
	if s.readHook == nil {
		return r
	}
	return s.readHook(path, r)
}

// releaseMmapReader decrements reference count (Phase 5)
// Issue #34 Phase 2.1: Now uses LRU cache Release method
func (s *ArchiverStage) releaseMmapReader(path string) {
	s.mmapCache.Release(path)
}

// analyzeChunkContentTypes determines optimal compression level for a chunk (Issue #105)
// Analyzes content types of all files (weighted by size) and returns the compression level
// for the predominant content type. Uses Magika metadata if available (Issue #30).
func (s *ArchiverStage) analyzeChunkContentTypes(files []chunking.File) compression.Level {
	// Count content types weighted by file size
	contentTypeCounts := make(map[compression.ContentType]int64)

	for _, file := range files {
		// Priority 1: Use Magika metadata if available (Issue #30)
		// Priority 2: Fall back to extension-based detection
		contentType := compression.DetectContentTypeWithMetadata(file.Path, file.Metadata)
		contentTypeCounts[contentType] += file.Size
	}

	// Find predominant content type by total size
	var predominantType compression.ContentType
	var maxSize int64
	for contentType, size := range contentTypeCounts {
		if size > maxSize {
			maxSize = size
			predominantType = contentType
		}
	}

	// Get optimal compression level for predominant type
	_, level := s.contentAwareCompressor.GetSettingsForContentType(predominantType)
	return level
}

// Process processes a single job (called by workers)
func (s *ArchiverStage) Process(ctx context.Context, job *Job) error {
	startTime := time.Now()

	// Check if files in this chunk are mostly pre-compressed
	compressibleCount := 0
	preCompressedCount := 0
	for _, file := range job.Chunk.Files {
		// #1732 review round 3: an interrupt ends the probe loop too, which
		// ran before the context was looked at.
		if err := ctx.Err(); err != nil {
			return err
		}
		// #1711 review: the probe reads the file through the contained open,
		// as the archive does. It opened the path, following links, blocking
		// on a FIFO, and reading up to 1 MiB of whatever was there. #1732
		// review round 3: and it doesn't wait for a lease to be broken; the
		// archive's read does, once.
		shouldCompress, _ := s.compressionDetector.ShouldCompress(file.Path, func() (*os.File, error) {
			return probeContainedSourceFile(s.config.SourcePath, file.Path, scannedID(file), s.config.mounts)
		})
		if shouldCompress {
			compressibleCount++
		} else {
			preCompressedCount++
			// Track files skipped for metrics
			s.filesSkipped.Add(1)
		}
	}

	// Decide whether to compress the entire archive
	// If >50% of files are already compressed, skip zstd compression
	useCompression := compressibleCount > preCompressedCount

	// Store compression decision in metadata
	if job.Metadata == nil {
		job.Metadata = make(map[string]string)
	}
	if useCompression {
		job.Metadata["compression"] = "zstd"
	} else {
		job.Metadata["compression"] = "none"
	}
	// #522: a framed chunk (compressed + framing on) will carry per-frame checksums
	// that tile the whole compressed object, so the uploader can skip the redundant
	// whole-object SHA-256. Decided here (before streaming) so the flag is set on
	// the job before it reaches the uploader — the frame list itself isn't ready
	// until the stream finishes.
	job.Framed = useCompression && s.config.FrameSize > 0
	job.Metadata["compressible_files"] = fmt.Sprintf("%d", compressibleCount)
	job.Metadata["precompressed_files"] = fmt.Sprintf("%d", preCompressedCount)

	// Issue #34 Phase 1.1: Get BufferedPipe from pool (blocks if pool exhausted)
	// This prevents 64GB memory leak (reuses 32 pipes instead of creating 1000+)
	pr, pw := s.pipePool.Get()

	// Issue #105: Analyze chunk content types to determine optimal compression level
	var encoder *zstd.Encoder
	var encoderPool *EncoderPool
	var compressionLevel compression.Level
	if useCompression {
		// #316: an explicit --compression-level pins every chunk and skips
		// content analysis; 0 keeps the automatic per-chunk behavior (#105).
		if s.config.CompressionLevel != 0 {
			compressionLevel = compression.Level(s.config.CompressionLevel)
		} else {
			compressionLevel = s.analyzeChunkContentTypes(job.Chunk.Files)
		}

		// Select encoder pool based on the chosen compression level.
		// createEncoderPools pre-builds the content-aware tiers plus the
		// override level, so a miss here means an internal inconsistency
		// rather than an unsupported user value; fall back to level 3 so
		// archiving still succeeds.
		pool, exists := s.encoderPools[compressionLevel]
		if !exists {
			compressionLevel = 3 // LevelDefault fallback
			pool = s.encoderPools[compressionLevel]
		}
		encoderPool = pool

		// Get encoder from pool - blocks if all encoders in use (natural backpressure)
		encoder = encoderPool.Get()

		// Store compression level in metadata for analysis
		job.Metadata["compression_level"] = fmt.Sprintf("%d", compressionLevel)
		job.CompressionLevel = int(compressionLevel) // #1447: the manifest records it
	}

	// Archive creation goroutine. #914: archiveDone closes when it has fully
	// exited, after its last write and the pipe close, so the pipe isn't returned
	// to the pool (and reused) while this goroutine can still touch it.
	archiveDone := make(chan struct{})
	job.archiveDone = archiveDone
	go func() {
		defer close(archiveDone) // registered first, so it runs last
		var tw *tar.Writer
		// fr is active only for compressed chunks with a positive --frame-size;
		// it cuts the zstd stream into random-access frames (#436). Left nil (and
		// inert) for plain .tar chunks and when framing is disabled, so the
		// single-frame byte layout is exactly as before.
		var fr *framer

		if useCompression {
			// cwC counts (and, when framing is active, hashes #439) compressed bytes
			// into the pipe; cwU counts the uncompressed tar position.
			// tw → cwU → encoder → cwC → pw.
			// #522: the per-frame hash is only read when frames are cut, so only pay
			// for it when framing is on (FrameSize > 0). With framing off the digest
			// was computed over every compressed byte and never used.
			var cwCHash hash.Hash
			if s.config.FrameSize > 0 {
				cwCHash = sha256.New()
			}
			cwC := &countingWriter{w: pw, h: cwCHash}
			encoder.Reset(cwC)
			cwU := &countingWriter{w: encoder}
			tw = tar.NewWriter(cwU)
			fr = &framer{tw: tw, encoder: encoder, cwU: cwU, cwC: cwC, frameSize: s.config.FrameSize}
		} else {
			// Skip compression — write the tar directly, but still count the
			// uncompressed tar position so every file's archive_offset is recorded
			// for random access (#492). No encoder / frameSize, so fr is not
			// active(): no frames are cut and the byte layout is exactly the plain
			// .tar as before; the framer only carries the offset counter.
			cwU := &countingWriter{w: pw}
			tw = tar.NewWriter(cwU)
			fr = &framer{tw: tw, cwU: cwU}
			// Track time saved by skipping compression
			// Estimate: ~1s per 100MB for zstd compression
			estimatedTimeSaved := (job.Chunk.TotalSize / (100 * 1024 * 1024)) * int64(time.Second)
			s.compressionTimeSaved.Add(estimatedTimeSaved)
		}

		// Close in the correct order so the FULL stream is flushed before the
		// reader (uploader) sees EOF (#275). Defers run LIFO, so this registers
		// the close chain that must run bottom-up: (1) flush the tar into the
		// encoder, (2) flush/close the encoder into the pipe, (3) close the
		// pipe. Closing pw before the encoder flushes its final zstd frame
		// truncates the last file — the bug this ordering fixes.
		//
		// #910: the tar and encoder Close errors were discarded, and the pipe was
		// closed cleanly regardless, so the uploader saw a normal EOF after a
		// failed flush. Now the first error closes the pipe WITH that error, and
		// the upload fails. Each Close still runs exactly once (#397).
		var streamErr error // the pipe was already closed with this error
		defer func() {
			err := tw.Close() // (1) flush all tar data into the encoder/pipe
			if useCompression {
				// (2) flush the encoder's final (trailing) frame into pw. Record
				// that frame before returning the encoder, then hand the index to
				// the uploader — cwU/cwC are final once Close returns (#436).
				if cerr := encoder.Close(); err == nil {
					err = cerr
				}
				if fr.active() {
					fr.finalize()
					job.SetFrames(fr.frames)
				}
				if encoderPool != nil {
					encoderPool.Put(encoder)
				}
			}
			// (3) runs last: the reader gets EOF only after all data.
			if err != nil && streamErr == nil {
				_ = pw.CloseWithError(fmt.Errorf("finish archive %s: %w", job.S3Key, err))
				return
			}
			_ = pw.Close()
		}()

		// Add all files to archive with parallel I/O optimization
		var totalSize int64
		if err := s.addFilesWithParallelIO(ctx, tw, fr, job, job.Chunk.Files, &totalSize); err != nil {
			var none *everyFileSkippedError
			if errors.As(err, &none) {
				job.markNothingStored() // #1766: before the uploader sees the error
			}
			streamErr = err
			_ = pw.CloseWithError(err)
			return
		}
		// #1820: the file bytes written, for the chunk's manifest entry. Before
		// the pipe closes (deferred above), so the uploader sees it at EOF.
		job.setArchivedBytes(totalSize)

		// Phase 3.3: Add padding if enabled and target size is set
		if s.padder != nil && job.TargetCompressedSize > 0 {
			// Calculate padding needed to reach target AFTER compression
			// Since padding is zero bytes, it compresses to nearly nothing with zstd
			// So we need to add padding to the uncompressed archive
			currentSize := totalSize

			// For now, use a simple estimate: assume 50% compression ratio
			// (This should be replaced with actual compression ratio from CompressedAwareChunker when Task #11 is complete)
			targetUncompressed := job.TargetCompressedSize * 2

			paddingNeeded := s.padder.CalculatePaddingSize(currentSize, targetUncompressed)

			// Validate padding ratio before adding
			if paddingNeeded > 0 {
				paddingRatio := float64(paddingNeeded) / float64(targetUncompressed)

				if paddingRatio <= s.config.MaxPaddingRatio {
					// The chunk's entry then records no writer, so its
					// decode isn't bounded (chunkWriter).
					job.setPadded()
					// Add padding as a special tar file entry
					header := &tar.Header{
						Name: ".padding",
						Mode: 0644,
						Size: paddingNeeded,
					}
					if err := tw.WriteHeader(header); err != nil {
						_ = pw.CloseWithError(fmt.Errorf("failed to write padding header: %w", err))
						return
					}

					// Write padding bytes
					paddingWritten, err := s.padder.PadToTarget(tw, 0, paddingNeeded)
					if err != nil {
						_ = pw.CloseWithError(fmt.Errorf("failed to write padding: %w", err))
						return
					}

					s.paddingBytesAdded.Add(paddingWritten)
					totalSize += paddingWritten

					// Store in metadata
					job.Metadata["padding_bytes"] = fmt.Sprintf("%d", paddingWritten)
					job.Metadata["padding_ratio"] = fmt.Sprintf("%.2f%%",
						float64(paddingWritten)/float64(totalSize)*100)
				} else {
					// Log warning but continue (padding ratio exceeds limit)
					job.Metadata["padding_skipped"] = fmt.Sprintf("ratio %.2f%% exceeds limit %.2f%%",
						paddingRatio*100, s.config.MaxPaddingRatio*100)
				}
			}
		}

		// ArchiveSize is the bytes archived, the files' contents and any
		// padding, before tar's headers and compression. What the chunk's
		// object stores is the archive bytes the uploader sent,
		// job.ArchiveBytesConsumed (#1702).
		job.ArchiveSize.Store(totalSize)
	}()

	// Store the reader in the job
	job.Archive = pr

	// Issue #34 Phase 1.1: Store pipe tracking info for pool return after upload
	job.pipeReader = pr
	job.pipeWriter = pw
	job.pipePool = s.pipePool

	// Generate S3 key with upload-ID/shard structure for multi-prefix optimization (Phase 3)
	// Format: uploads/{upload-id}/shard-{shard_id}/chunk-{chunk_id}.tar.zst
	// This distributes S3 request load across multiple prefixes (8× request rate capacity)
	//
	// #316: the shard is chosen here, once, by the --shard-strategy assigner, and
	// then reused for the S3 key, job.ShardID, and selectOutput's channel pick.
	// Previously the key used job.ID % shardCount while selectOutput separately
	// computed job.Chunk.ID % shardCount, so the two could disagree.
	shardID := s.shardAssigner.assign(&job.Chunk)
	uploadID := s.config.UploadID
	if uploadID == "" {
		uploadID = "default" // Fallback for tests without upload ID
	}

	extension := ".tar"
	if useCompression {
		extension = ".tar.zst"
	}
	job.S3Key = fmt.Sprintf("uploads/%s/shard-%d/chunk-%d%s",
		uploadID, shardID, job.ID, extension)

	// Issue #103: Populate shard context for error reporting
	job.ShardID = shardID
	job.ShardPrefix = fmt.Sprintf("shard-%d", shardID)

	// Send to output channel (Phase 3.2: uses selectOutput() for sharding)
	select {
	case <-ctx.Done():
		_ = pr.Close()
		return ctx.Err()
	case s.selectOutput(job) <- job:
		s.jobsProcessed.Add(1)
		s.bytesProcessed.Add(job.ArchiveSize.Load())

		s.mu.Lock()
		s.stats.TotalTime += time.Since(startTime)
		s.mu.Unlock()

		return nil
	}
}

// Stats returns stage statistics
func (s *ArchiverStage) Stats() StageStats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := s.stats
	stats.JobsProcessed = s.jobsProcessed.Load()
	stats.JobsFailed = s.jobsFailed.Load()
	stats.BytesProcessed = s.bytesProcessed.Load()
	stats.ActiveWorkers = s.config.Workers - s.pool.AvailableWorkers()

	if stats.JobsProcessed > 0 {
		stats.AverageTime = stats.TotalTime / time.Duration(stats.JobsProcessed)
	}

	// Phase 3.2: Add shard distribution to metadata for load balancing analysis
	if s.shardDistribution != nil {
		if stats.Metadata == nil {
			stats.Metadata = make(map[string]interface{})
		}
		shardDist := make(map[string]interface{})
		for shardName, count := range s.shardDistribution {
			shardDist[shardName] = atomic.LoadInt64(count)
		}
		stats.Metadata["shard_distribution"] = shardDist
	}

	return stats
}

// GetCompressionStats returns compression optimization statistics
func (s *ArchiverStage) GetCompressionStats() (filesSkipped int64, timeSaved time.Duration) {
	return s.filesSkipped.Load(), time.Duration(s.compressionTimeSaved.Load())
}

// GetPaddingStats returns Phase 3.3 archive padding statistics
func (s *ArchiverStage) GetPaddingStats() int64 {
	return s.paddingBytesAdded.Load()
}

// worker processes jobs from the input channel
func (s *ArchiverStage) worker(ctx context.Context) {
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
				s.jobsFailed.Add(1)

				// Still send to output for error handling (Phase 3.2: uses selectOutput())
				select {
				case <-ctx.Done():
					return
				case s.selectOutput(job) <- job:
				}
			}
		}
	}
}

// fileData represents a file that has been read into memory
type fileData struct {
	Path string
	Info os.FileInfo
	Data []byte
	Err  error
	Done chan struct{}

	// Phase 5: Support for partial file reads
	File chunking.File // Full file metadata including offset/length for splits

	// hashes holds Data's hashes when per-file checksums are on (#271, #987).
	hashes *fileHasher
}

// addFilesWithParallelIO adds files to archive with parallel I/O optimization
// Files are read in parallel by a worker pool, but written to tar sequentially
// to maintain tar format integrity. This provides 4-8x speedup for I/O bound workloads.
// ctx ends an open's wait for a lease to be broken (#1732 review round 3).
func (s *ArchiverStage) addFilesWithParallelIO(ctx context.Context, tw *tar.Writer, fr *framer, job *Job, files []chunking.File, totalSize *int64) error {
	// For very small file counts, parallel I/O overhead isn't worth it
	if len(files) < 3 {
		skipped := 0
		for _, file := range files {
			n, err := s.addFileToArchiveWithMetadata(ctx, tw, fr, job, file)
			*totalSize += n // #1820: what was written, not the scan's size
			if sk, ok := skipWhole(file, err); ok {
				job.noteSkipped(file, sk) // #1766
				skipped++
				if err := fr.maybeCut(); err != nil { // after a member written whole
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
		}
		return everyFileSkipped(job, files, skipped)
	}

	// Create channels for parallel I/O
	fileChan := make(chan *fileData, runtime.NumCPU())
	errChan := make(chan error, 1)

	// Start worker pool to read files in parallel
	numWorkers := runtime.NumCPU()
	var wg sync.WaitGroup

	for i := 0; i < numWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			// #1010: every read goes through openContainedSourceFile, like the
			// streaming path. This path used os.Stat and os.ReadFile, which skipped
			// the CSH-SEC-001 containment (a path swapped to a symlink after the scan
			// was followed out of the tree) and blocked forever opening a FIFO. The
			// header's file info now comes from the opened file, too.
			for fd := range fileChan {
				// Phase 5 Optimized: Use mmap for split files to enable zero-copy sharing
				if fd.File.TotalParts > 1 {
					// Try to use mmap for large files (shared across all parts)
					mmapReader, mapped, usedMmap, err := s.getMmapReader(ctx, fd.Path, scannedID(fd.File))
					if err != nil {
						fd.Err = fmt.Errorf("failed to open file: %w", err)
						close(fd.Done)
						continue
					}

					if usedMmap {
						info, err := changetime.Stat(mapped)
						if err != nil {
							fd.Err = fmt.Errorf("failed to stat file: %w", err)
							s.releaseMmapReader(fd.Path)
							close(fd.Done)
							continue
						}
						fd.Info = info
						// Use mmap - read directly from mapped memory at offset
						offset := fd.File.Offset
						length := fd.File.Length
						if length == 0 {
							length = fd.File.Size
						}

						// ReadAt from mmap (zero-copy from OS perspective): one
						// ReadAt through the section, wrapped by readHook when a
						// test set it.
						partData := make([]byte, length)
						n, err := io.ReadFull(s.hookRead(fd.Path, io.NewSectionReader(mmapReader, offset, length)), partData)
						if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
							fd.Err = fmt.Errorf("failed to read from mmap: %w", err)
							s.releaseMmapReader(fd.Path)
							close(fd.Done)
							continue
						}
						// #2200: the mapping shows the file as it is, so a
						// part read while the file was rewritten is torn. It
						// fails rather than being read again: the file's other
						// parts are read at other times.
						err = checkUnchanged(fd.Path, mapped, info)
						s.releaseMmapReader(fd.Path)
						if err != nil {
							fd.Err = err
							close(fd.Done)
							continue
						}
						fd.Data = partData[:n]
					} else {
						// File too small for mmap - use regular read. #2200: a
						// part whose file changed during the read fails, as above.
						data, info, err := s.readContainedFile(ctx, fd.Path, scannedID(fd.File))
						if err != nil {
							fd.Err = fmt.Errorf("failed to read file: %w", err)
							close(fd.Done)
							continue
						}
						fd.Info = info

						// Slice the data based on offset/length
						offset := fd.File.Offset
						length := fd.File.Length
						if length == 0 {
							length = fd.File.Size
						}

						// Bounds check
						if offset+length > int64(len(data)) {
							length = int64(len(data)) - offset
						}
						if offset < 0 || offset >= int64(len(data)) {
							fd.Err = fmt.Errorf("invalid offset %d for file size %d", offset, len(data))
							close(fd.Done)
							continue
						}

						// Create a slice with the data
						partData := make([]byte, length)
						copy(partData, data[offset:offset+length])
						fd.Data = partData
					}
				} else {
					// Not a split file - read entire file normally. #2200: and
					// again, a bounded number of times, while it changes during
					// the read.
					data, info, err := s.readUnchangedFile(ctx, fd.Path, scannedID(fd.File))
					if err != nil {
						fd.Err = fmt.Errorf("failed to read file: %w", err)
					} else {
						fd.Data = data
						fd.Info = info
					}
				}

				// #987: hash here, where the reads run in parallel, rather than in
				// the sequential tar writer, so adding the MD5 for DVC doesn't
				// slow the writer.
				if fd.Err == nil && job != nil && s.config.FileChecksums {
					fd.hashes = newFileHasher(fd.File)
					_, _ = fd.hashes.Write(fd.Data)
				}

				// Signal that file has been read
				close(fd.Done)
			}
		}()
	}

	// Goroutine to close workers when done
	go func() {
		wg.Wait()
		close(errChan)
	}()

	// Process files: dispatch reads in parallel, write to tar sequentially
	skipped := 0
	for _, file := range files {
		// Create file data structure; the worker fills in Info from the file it
		// opens (#1010).
		fd := &fileData{
			Path: file.Path,
			Done: make(chan struct{}),
			File: file, // Phase 5: Store full file metadata for partial reads
		}

		// Dispatch read to worker pool (non-blocking)
		select {
		case fileChan <- fd:
			// Read dispatched successfully
		case err := <-errChan:
			close(fileChan)
			return err
		}

		// Wait for file to be read (parallel I/O happening in background)
		<-fd.Done

		// Check for read error. #1766: a file that vanished, was replaced, or
		// changed during each of its reads is left out of the chunk, which
		// holds the rest.
		if sk, ok := skipWhole(fd.File, fd.Err); ok {
			job.noteSkipped(fd.File, sk)
			skipped++
			continue
		}
		if fd.Err != nil {
			close(fileChan)
			return fmt.Errorf("failed to read file %s: %w", fd.Path, fd.Err)
		}

		// Write to tar sequentially (fast, data already in memory)
		if err := s.addFileToArchiveFromMemoryWithMetadata(tw, fr, job, fd.File, fd.Info, fd.Data, fd.hashes); err != nil {
			close(fileChan)
			return err
		}

		*totalSize += int64(len(fd.Data)) // #1820: what was written, not the scan's size
	}

	// Close file channel to signal workers to exit
	close(fileChan)

	// Wait for workers to finish
	wg.Wait()

	// Check for any worker errors
	select {
	case err := <-errChan:
		if err != nil {
			return err
		}
	default:
	}

	return everyFileSkipped(job, files, skipped)
}

// archiveMemberPath is the tar member name for a file at path: path in slash
// form (#1047). The scanner already emits slash paths; this keeps a chunk built
// with OS-native paths from writing backslash names on Windows, which restore on
// Unix as flat files with backslashes in their names. On Unix it is the identity.
func archiveMemberPath(path string) string {
	return filepath.ToSlash(path)
}

// addFileToArchiveWithMetadata adds a file to archive with full metadata support (Phase 5)
// Supports partial file reads with offset/length for split files. It returns
// the bytes of the file it wrote (#1820).
func (s *ArchiverStage) addFileToArchiveWithMetadata(ctx context.Context, tw *tar.Writer, fr *framer, job *Job, file chunking.File) (int64, error) {
	// Open through a root anchored at the source dir (CSH-SEC-001).
	f, err := openContainedSourceFile(ctx, s.config.SourcePath, file.Path, scannedID(file), s.config.mounts)
	if err != nil {
		return 0, fmt.Errorf("failed to open file: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	// Seek to offset for partial reads
	if file.Offset > 0 {
		if _, err := f.Seek(file.Offset, io.SeekStart); err != nil {
			return 0, fmt.Errorf("failed to seek to offset %d: %w", file.Offset, err)
		}
	}

	// Get file info for tar header, and checkUnchanged (#2418: its change
	// time on Windows too)
	info, err := changetime.Stat(f)
	if err != nil {
		return 0, fmt.Errorf("failed to stat file: %w", err)
	}

	// Determine read length. #910: a whole file is archived at its size NOW, not
	// the scan's, and that size is what the manifest records (noteArchivedSize).
	// Using the scan size wrote a header the content couldn't match: a shrunk file
	// left a truncated tar and a grown one was silently cut to a prefix. A split
	// part can't be re-cut here, so a changed split file fails.
	length := file.Length
	if length == 0 {
		length = file.Size
	}
	if file.TotalParts > 1 {
		if info.Size() != file.Size {
			return 0, fmt.Errorf("%s changed size since the scan (%d to %d bytes); upload it again", file.Path, file.Size, info.Size())
		}
	} else {
		length = info.Size()
	}

	// Create tar header
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return 0, fmt.Errorf("failed to create tar header: %w", err)
	}
	header.Mode = int64(manifest.UnixModeBits(info.Mode())) // #1439: no 0666 from Windows

	// Update header with correct size and name
	header.Size = length

	// For split files, modify the name to include part information
	if file.TotalParts > 1 {
		header.Name = fmt.Sprintf("%s.part%d", archiveMemberPath(file.Path), file.PartIndex)

		// Add PAX records for split file metadata
		if header.PAXRecords == nil {
			header.PAXRecords = make(map[string]string)
		}
		header.PAXRecords["CARGOSHIP.part_index"] = fmt.Sprintf("%d", file.PartIndex)
		header.PAXRecords["CARGOSHIP.total_parts"] = fmt.Sprintf("%d", file.TotalParts)
		header.PAXRecords["CARGOSHIP.offset"] = fmt.Sprintf("%d", file.Offset)
		header.PAXRecords["CARGOSHIP.original_path"] = archiveMemberPath(file.Path)
	} else {
		header.Name = archiveMemberPath(file.Path)
	}

	// Write header
	if err := tw.WriteHeader(header); err != nil {
		return 0, fmt.Errorf("failed to write tar header: %w", err)
	}

	// #436: the file's data starts at the current uncompressed tar offset.
	fr.recordOffset(job, file)

	// Copy file content with length limit. When per-file checksums are enabled
	// (#271) we hash the content as it's copied, via a TeeReader — an accepted
	// trade of the zero-copy path for the integrity guarantee. When the framer is
	// active (#502) we copy in blocks so a large file is cut into many ~frameSize
	// frames rather than one unseekable frame; that copier also reads from an
	// io.Reader, so it composes with the checksum TeeReader. Only the plain,
	// checksum-off, unframed case keeps the platform zero-copy (splice/sendfile)
	// fast path. The same pass takes the file's MD5 for DVC (#987).
	var hasher *fileHasher
	counted := &countingReader{r: io.LimitReader(s.hookRead(file.Path, f), length)}
	var src io.Reader = counted
	if job != nil && s.config.FileChecksums {
		hasher = newFileHasher(file)
		src = io.TeeReader(src, hasher)
	}
	var copied int64
	switch {
	case fr.active():
		if err := s.copyFileFramed(tw, fr, src); err != nil {
			return 0, fmt.Errorf("failed to write file content: %w", err)
		}
		copied = counted.n
	case hasher != nil || s.readHook != nil: // a test's readHook reads through the reader
		if err := s.copyFileToArchivePlain(tw, src); err != nil {
			return 0, fmt.Errorf("failed to write file content: %w", err)
		}
		copied = counted.n
	default:
		n, err := s.copyFileToArchive(tw, f, length)
		if err != nil {
			return 0, fmt.Errorf("failed to write file content: %w", err)
		}
		copied = n
	}
	// #910: the file shrank while it was being read. The tar entry would be
	// short (a truncated archive that only file-level checks catch). #1766: so
	// the entry is filled out with zeros, which keeps the tar whole, and the
	// stat below finds the change and leaves the file out. One the stat finds
	// unchanged fails the chunk loudly, as before.
	written := copied
	if copied < length {
		if err := padArchiveEntry(tw, length-copied); err != nil {
			return copied, fmt.Errorf("failed to write file content: %w", err)
		}
		written = length
	}
	// #2200: a file rewritten in place while it was copied (the same size, or
	// grown) was stored torn, with the old modification time and the torn
	// bytes' checksum. Its bytes are in the tar stream, which can't be rewound
	// (an uploader may have sent them already), and a second member of the
	// same name wouldn't help: restore and `verify --deep` take a name's first
	// member (#1046). #1766: so the member stays, and the file is left out of
	// the chunk (skipWhole): the manifest doesn't name it, restore and `verify
	// --deep` pass over a member it doesn't name, and the next run archives the
	// file again. A split part fails the chunk, as before. Recorded only after
	// the check, the size, modification time and checksum describe bytes that
	// were stored.
	if err := checkUnchanged(file.Path, f, info); err != nil {
		return written, err
	}
	if written != copied {
		return written, fmt.Errorf("%s changed while being archived: copied %d of %d bytes; upload it again", file.Path, copied, length)
	}
	noteArchivedSize(job, file, length, info.ModTime()) // #910; a split part keeps the scan's
	if hasher != nil {
		hasher.record(job, file)
	}
	s.warnChangedSize(file, copied)

	// #436: at this file boundary, cut a new zstd frame if the current one is full
	// (catches the tail of a large file and batches of small files).
	return copied, fr.maybeCut()
}

// copyFileToArchivePlain copies from an arbitrary reader (e.g. a TeeReader used
// for checksumming) to the tar writer. Unlike copyFileToArchive it can't use
// the platform zero-copy path because the source isn't a plain *os.File.
func (s *ArchiverStage) copyFileToArchivePlain(tw *tar.Writer, r io.Reader) error {
	_, err := io.Copy(tw, r)
	return err
}

// copyFileFramed copies r into the current tar entry, cutting a new zstd frame
// each time the current frame fills to frameSize — so a large file spans many
// independently-decodable frames rather than one unseekable frame (#502). Used
// only when the framer is active; the inactive and zero-copy paths are untouched.
// Reading in bounded blocks keeps frame sizes close to frameSize regardless of
// how much r returns per Read.
func (s *ArchiverStage) copyFileFramed(tw *tar.Writer, fr *framer, r io.Reader) error {
	// Write granularity for the frame-full check: 1 MiB, but never larger than
	// frameSize (so a small frameSize still yields frames near that size).
	block := int64(1 << 20)
	if fr.frameSize > 0 && fr.frameSize < block {
		block = fr.frameSize
	}
	buf := make([]byte, block)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if _, werr := tw.Write(buf[:n]); werr != nil {
				return werr
			}
			if cerr := fr.maybeCutMidFile(); cerr != nil {
				return cerr
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// fileHasher takes, in one pass over a file's bytes, the hashes the manifest
// records for it: the SHA-256 (#271) and, for a whole file, the MD5 that DVC
// compares (#987). A split part gets no MD5: DVC's covers the whole file, and
// the parts are archived apart, in chunks of their own.
type fileHasher struct {
	io.Writer // both hashes
	sha       hash.Hash
	md5       hash.Hash // nil for a split part
}

// newFileHasher returns the hasher for file.
func newFileHasher(file chunking.File) *fileHasher {
	h := &fileHasher{sha: sha256.New()}
	h.Writer = h.sha
	if file.TotalParts <= 1 {
		h.md5 = md5.New() //nolint:gosec // DVC's content hash, not a security use // nosemgrep: go.lang.security.audit.crypto.use_of_weak_crypto.use-of-md5 -- DVC protocol hash, not security
		h.Writer = io.MultiWriter(h.sha, h.md5)
	}
	return h
}

// record stores the hashes on job, keyed as fileChecksumKey keys file.
func (h *fileHasher) record(job *Job, file chunking.File) {
	key := fileChecksumKey(file)
	job.SetFileChecksum(key, hex.EncodeToString(h.sha.Sum(nil)))
	if h.md5 != nil {
		job.SetFileContentHash(key, hex.EncodeToString(h.md5.Sum(nil)))
	}
}

// fileChecksumKey returns the map key under which a file's (or split part's)
// content hash is recorded on the job. Whole files key by path; split-file
// parts key by "path#partIndex" so each part's hash is distinct (#271).
func fileChecksumKey(file chunking.File) string {
	if file.TotalParts > 1 {
		return fmt.Sprintf("%s#%d", file.Path, file.PartIndex)
	}
	return file.Path
}

// addFileToArchiveFromMemoryWithMetadata adds a file to tar from in-memory data
// with metadata (Phase 5). hashes, when non-nil, holds data's hashes, taken by
// the reader, and is recorded on job.
func (s *ArchiverStage) addFileToArchiveFromMemoryWithMetadata(tw *tar.Writer, fr *framer, job *Job, file chunking.File, info os.FileInfo, data []byte, hashes *fileHasher) error {
	// Create tar header
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return fmt.Errorf("failed to create tar header: %w", err)
	}
	header.Mode = int64(manifest.UnixModeBits(info.Mode())) // #1439: no 0666 from Windows

	// Update header with actual data size (for partial reads)
	header.Size = int64(len(data))

	// #910: the header holds the length actually read, so the manifest must
	// record it too, or frame restore slices the scan-time size and pads a
	// shrunk file with the next file's bytes. A split part must match its planned
	// length exactly.
	if file.TotalParts > 1 {
		want := file.Length
		if want == 0 {
			want = file.Size
		}
		if int64(len(data)) != want {
			return fmt.Errorf("%s changed size since the scan (part %d read %d of %d bytes); upload it again",
				file.Path, file.PartIndex, len(data), want)
		}
	} else {
		noteArchivedSize(job, file, int64(len(data)), info.ModTime())
	}

	// For split files, modify the name to include part information
	if file.TotalParts > 1 {
		header.Name = fmt.Sprintf("%s.part%d", archiveMemberPath(file.Path), file.PartIndex)

		// Add PAX records for split file metadata
		if header.PAXRecords == nil {
			header.PAXRecords = make(map[string]string)
		}
		header.PAXRecords["CARGOSHIP.part_index"] = fmt.Sprintf("%d", file.PartIndex)
		header.PAXRecords["CARGOSHIP.total_parts"] = fmt.Sprintf("%d", file.TotalParts)
		header.PAXRecords["CARGOSHIP.offset"] = fmt.Sprintf("%d", file.Offset)
		header.PAXRecords["CARGOSHIP.original_path"] = archiveMemberPath(file.Path)
	} else {
		header.Name = archiveMemberPath(file.Path)
	}

	// Write header
	if err := tw.WriteHeader(header); err != nil {
		return fmt.Errorf("failed to write tar header: %w", err)
	}

	// #436: the file's data starts at the current uncompressed tar offset.
	fr.recordOffset(job, file)

	// Write data from memory. When the framer is active (#502), sub-frame a large
	// in-memory file the same way as the streaming path so it stays seekable;
	// otherwise a single write preserves the prior behavior.
	if fr.active() {
		if err := s.copyFileFramed(tw, fr, bytes.NewReader(data)); err != nil {
			return fmt.Errorf("failed to write file content: %w", err)
		}
	} else {
		if _, err := tw.Write(data); err != nil {
			return fmt.Errorf("failed to write file content: %w", err)
		}
	}

	// #271: the reader hashed the content in memory, with no additional I/O.
	if job != nil && hashes != nil {
		hashes.record(job, file)
	}
	s.warnChangedSize(file, int64(len(data)))

	// #436: at this file boundary, cut a new zstd frame if the current one is full.
	return fr.maybeCut()
}

// StreamingArchiveReader wraps a pipe reader to track bytes read
type StreamingArchiveReader struct {
	reader     io.ReadCloser
	bytesRead  int64
	mu         sync.Mutex
	onProgress func(int64)
}

// NewStreamingArchiveReader creates a new streaming archive reader
func NewStreamingArchiveReader(reader io.ReadCloser) *StreamingArchiveReader {
	return &StreamingArchiveReader{
		reader: reader,
	}
}

// Read implements io.Reader
func (r *StreamingArchiveReader) Read(p []byte) (n int, err error) {
	n, err = r.reader.Read(p)

	r.mu.Lock()
	r.bytesRead += int64(n)
	bytes := r.bytesRead
	r.mu.Unlock()

	if r.onProgress != nil && n > 0 {
		r.onProgress(bytes)
	}

	return n, err
}

// Close implements io.Closer
func (r *StreamingArchiveReader) Close() error {
	return r.reader.Close()
}

// BytesRead returns the total bytes read
func (r *StreamingArchiveReader) BytesRead() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bytesRead
}

// SetProgressCallback sets a callback for progress updates
func (r *StreamingArchiveReader) SetProgressCallback(callback func(int64)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onProgress = callback
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
