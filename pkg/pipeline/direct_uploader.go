// Package pipeline provides streaming pipeline for CargoShip v0.5.0
package pipeline

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/changetime"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// DirectFilesSegment is the key segment direct-mode objects live under:
// <prefix>/uploads/<upload-id>/files/<relative path> (#1020). It keeps source
// files out of the namespace of CargoShip's own objects (manifest*.json*).
const DirectFilesSegment = "files"

// MaxSinglePutSize is the largest object one PutObject can write (5 GiB). Direct
// mode stores each file with one PutObject, so it can't store a larger file
// (#1047).
const MaxSinglePutSize int64 = 5 << 30

// errTooLargeForDirect is the error for a file direct mode can't store.
func errTooLargeForDirect(path string, size int64) error {
	return fmt.Errorf("%s is %d bytes, over the 5 GiB a single PutObject can write, so direct mode can't store it; "+
		"upload without --direct-upload/--force-direct-upload to pack it into chunks (#1047)", path, size)
}

// oversizeDirectFile returns the first file under root, after the config's
// exclusions and include list, that direct mode can't store (over
// MaxSinglePutSize), or "" when there is none. Like the scan, it skips
// directories, symlinks and other non-regular files, and a stopped restore's
// temporary files (scanStores).
func oversizeDirectFile(root string, cfg *PipelineConfig) (string, int64, error) {
	var include map[string]bool
	if len(cfg.IncludeOnlyFiles) > 0 {
		include = make(map[string]bool, len(cfg.IncludeOnlyFiles))
		for _, rel := range cfg.IncludeOnlyFiles {
			include[rel] = true
		}
	}
	var found string
	var size int64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			return nil // the scan decides what an unreadable path means
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil || rel == "." {
			return nil
		}
		if manifest.MatchesExcludePattern(rel, cfg.ExcludePatterns) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !scanStores(d.Name(), d.Type()) { // #2660: nor a restore's temporary file
			return nil
		}
		if include != nil && !include[rel] {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || info.Size() <= MaxSinglePutSize {
			return nil
		}
		found, size = path, info.Size()
		return filepath.SkipAll
	})
	return found, size, err
}

// directModeFits checks, before anything is sent, that direct mode can store
// every file under rootPath (#1047). When one is over MaxSinglePutSize, an
// automatic choice of direct mode falls back to chunks (false, nil), and an
// explicit --direct-upload or --force-direct-upload fails.
func (p *Pipeline) directModeFits(rootPath string) (bool, error) {
	big, size, err := oversizeDirectFile(rootPath, p.config)
	switch {
	case err != nil:
		return false, fmt.Errorf("check file sizes for direct upload: %w", err)
	case big == "":
		return true, nil
	case p.config.ForceDirectUpload || p.config.EnableDirectUpload:
		return false, errTooLargeForDirect(big, size)
	}
	p.infof("📦 Not using direct upload: %s is over the 5 GiB a single PutObject can write; packing files into chunks\n", big)
	return false, nil
}

// RequireChunkedUpload makes cfg's upload pack every file into chunks: direct
// mode is never chosen, automatically or otherwise. Direct mode stores each
// file as its own object keyed by its path, so an --encrypt-manifest upload,
// which exists to hide file names, must not use it (#1037). The automatic
// choice requires fileCount <= DirectUploadMaxFiles, which no count meets when
// the limit is negative.
func RequireChunkedUpload(cfg *PipelineConfig) {
	cfg.EnableDirectUpload = false
	cfg.ForceDirectUpload = false
	DisableAutoDirectUpload(cfg)
}

// DisableAutoDirectUpload stops cfg's upload from choosing direct mode on its
// own (#1243); an explicit EnableDirectUpload or ForceDirectUpload still uses
// it. NewPipeline turns EnableAutoDirectUpload back on whenever neither is set,
// so this sets the file-count limit, which no count meets when negative.
func DisableAutoDirectUpload(cfg *PipelineConfig) {
	cfg.DirectUploadMaxFiles = -1
}

// KeepDirectUpload makes cfg's upload store each file as its own object, as
// the version it builds on does, whatever the automatic thresholds say of the
// tree now (#1798 review round 1). An incremental keeps its parent's transfer
// mode, so a dataset's mode changes only at a full version, and a prune of it
// doesn't meet a mixed chain. As the automatic choice does, it still packs
// into chunks when a file is over what one PutObject stores, rather than
// fail. An --encrypt-manifest upload stays chunked (#1037), and
// RequireChunkedUpload and DisableAutoDirectUpload still win.
func KeepDirectUpload(cfg *PipelineConfig) {
	cfg.directKept = true
}

// PlanDirectUpload reports whether an upload of rootPath with cfg will store
// each file as its own object (direct mode) rather than pack files into chunks.
// It is the choice the pipeline makes when it starts, on the same walk of
// rootPath, with NewPipeline's defaults applied to a copy of cfg, so an estimate
// made before the upload can count the objects it stores (#1294). It prints
// nothing and doesn't change cfg. The error is one the upload would fail with
// before storing anything: an explicit direct upload of a file over
// MaxSinglePutSize.
func PlanDirectUpload(ctx context.Context, cfg *PipelineConfig, rootPath string) (bool, error) {
	c := *cfg
	applyDirectUploadDefaults(&c)
	c.Quiet = true
	choice, err := (&Pipeline{config: &c}).chooseTransferMode(ctx, rootPath)
	return choice.direct, err
}

// PlanDirectUploadFor is PlanDirectUpload for a workload already counted:
// fileCount files and totalSize bytes under rootPath, as EstimateWorkload
// counts them (CalculationResult's FileCount and RawSize), so a caller that
// has them needn't walk the tree again (#1632). It walks rootPath only for a
// total over MaxSinglePutSize, to look for a file direct mode can't store.
//
// #1628 item 6: when cfg names the files to store (IncludeOnlyFiles), the
// workload is those files', as the pipeline counts it (workloadOf), not the
// tree's that a caller counted, so the plan stays the pipeline's choice. They
// are a list, each stat'ed, not a walk.
func PlanDirectUploadFor(cfg *PipelineConfig, rootPath string, fileCount, totalSize int64) (bool, error) {
	c := *cfg
	applyDirectUploadDefaults(&c)
	c.Quiet = true
	if !c.UseRealS3 {
		return false, nil
	}
	if len(c.IncludeOnlyFiles) > 0 {
		var err error
		if fileCount, totalSize, err = workloadOf(context.Background(), &c, rootPath); err != nil {
			return false, nil // as chooseTransferMode: a workload that can't be counted packs chunks
		}
	}
	return (&Pipeline{config: &c}).directForWorkload(rootPath, fileCount, totalSize)
}

// directManifestBuilder is the interface satisfied by *manifest.Builder for direct upload mode.
// Using a minimal interface keeps direct_uploader.go decoupled from the concrete type.
type directManifestBuilder interface {
	// RecordDirect records a stored file's key, the checksum, MD5 (#987),
	// size and modification time of the bytes sent (#1015), and the file's
	// Unix mode bits (#1241), all in one call (#1628), so a partial-manifest
	// save records all of it or none.
	RecordDirect(path string, r manifest.DirectFileRecord)
}

// The pipeline finds the direct builder by asserting this interface on its
// manifest builder, so a missing method would drop every direct file's record.
var _ directManifestBuilder = (*manifest.Builder)(nil)

// S3Uploader is an interface for uploading to S3 (allows mocking)
type S3Uploader interface {
	PutObject(ctx context.Context, input *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error)

	// Multipart upload methods (required for streaming large objects)
	CreateMultipartUpload(ctx context.Context, input *s3.CreateMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error)
	UploadPart(ctx context.Context, input *s3.UploadPartInput, opts ...func(*s3.Options)) (*s3.UploadPartOutput, error)
	CompleteMultipartUpload(ctx context.Context, input *s3.CompleteMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error)
	AbortMultipartUpload(ctx context.Context, input *s3.AbortMultipartUploadInput, opts ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
}

// DirectUploaderConfig configures the direct uploader stage
type DirectUploaderConfig struct {
	S3Client        S3Uploader            // AWS S3 client (interface for testability)
	Bucket          string                // Target S3 bucket
	Prefix          string                // S3 key prefix (optional)
	UploadID        string                // Upload session ID; keys are isolated under uploads/<id>/ so distinct uploads never share an object key (#591)
	SourcePath      string                // Source root; keys preserve each file's path relative to it (#480)
	mounts          *smbMounts            // The run's SMB mounts, which each file's identity is checked on (#1732 review round 6)
	FileChecksums   bool                  // Record a SHA-256 per file in the manifest (CSH-SEC-002; on by default, --no-file-checksums opts out)
	Workers         int                   // Number of concurrent upload workers
	MaxRetries      int                   // Maximum upload retry attempts
	RetryDelay      time.Duration         // Delay between retries
	WorkerPool      *AdaptiveWorkerPool   // Optional: Use adaptive worker pool
	ManifestBuilder directManifestBuilder // Optional: records S3Key per file after upload
	// SSEKMSKeyID, when set, stores every object with SSE-KMS under this key, and
	// StorageClass sets the objects' class (#946: direct uploads applied neither).
	SSEKMSKeyID  string
	StorageClass types.StorageClass
	// TierSelector, when enabled (--auto-tier), picks each object's class from
	// its own file's access time, in place of StorageClass (#1014). A tier the
	// tier-aware chunker pre-assigned to the file's chunk wins over both.
	TierSelector *StorageTierSelector
	// TagChunks writes each object with the lifecycle tag (PipelineConfig.TagChunks, #1077).
	TagChunks bool
	// Stored, on a resumed upload, reports whether the interrupted run already
	// stored file, unchanged, at key, so it is not sent again (#1318). Nil
	// sends every file.
	Stored func(ctx context.Context, file chunking.File, key string) (bool, error)
	// StoredClass, on a resumed upload, returns the class of the object that
	// Stored reported the interrupted run stored file in, this run keying it
	// at key, given rule, the class this run picks for it (#1497: the budget
	// records each class the upload is in). Nil is rule.
	StoredClass func(ctx context.Context, file chunking.File, key string, rule types.StorageClass) types.StorageClass
	// OnFileStored, when set, is called after each file is stored, so the
	// first resume-state save happens once the first file lands (#1244, #1318).
	OnFileStored func()
}

// DirectUploaderStage uploads files directly to S3 without archiving or compression
// This provides maximum speed at the cost of more S3 operations
type DirectUploaderStage struct {
	config *DirectUploaderConfig
	input  <-chan *Job
	output chan<- *Job
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.RWMutex
	stats  StageStats

	// sent lists the key of every object this run sent a PUT for, so a failed
	// upload's cleanup can delete them (#1338).
	sentMu sync.Mutex
	sent   []string
	// stored is the keys of sent that S3 answered as stored (#2880 review,
	// round 6). sentMu guards it.
	stored map[string]bool
	// answers is how S3 answered the PUTs of each key of sent (#2880
	// review, round 7). sentMu guards it.
	answers map[string]*writeAnswers

	// Atomic counters
	jobsProcessed  atomic.Int64
	filesProcessed atomic.Int64
	filesSkipped   atomic.Int64 // stored by the interrupted run this one resumes (#1318)
	bytesProcessed atomic.Int64

	// Worker pool
	pool *AdaptiveWorkerPool

	// keys maps each object key this upload stores to the file it holds, so
	// two files can't share one (#1335).
	keysMu sync.Mutex
	keys   map[string]string

	// warnedSize holds the paths warnChangedSize has warned of (#1822 review
	// round 1).
	warnedSize sync.Map
}

// NewDirectUploaderStage creates a new direct uploader stage
func NewDirectUploaderStage(config *DirectUploaderConfig, input <-chan *Job, output chan<- *Job) (*DirectUploaderStage, error) {
	if config == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}
	if config.mounts == nil { // #1732 review round 7, as NewScannerStage
		config.mounts = newSMBMounts()
	}
	if config.S3Client == nil {
		return nil, fmt.Errorf("S3Client cannot be nil")
	}
	if config.Bucket == "" {
		return nil, fmt.Errorf("bucket cannot be empty")
	}
	if config.Workers <= 0 {
		config.Workers = 256 // Default to 256 workers (match s5cmd)
	}
	if config.MaxRetries <= 0 {
		config.MaxRetries = 3
	}
	if config.RetryDelay <= 0 {
		config.RetryDelay = time.Second
	}

	stage := &DirectUploaderStage{
		config: config,
		input:  input,
		output: output,
		stats: StageStats{
			Name: "direct_uploader",
		},
	}

	// Store optional pool reference
	stage.pool = config.WorkerPool

	return stage, nil
}

// Name returns the stage name
func (s *DirectUploaderStage) Name() string {
	return "direct_uploader"
}

// Start starts the direct uploader stage
func (s *DirectUploaderStage) Start(ctx context.Context) error {
	// Create child context from parent (inherits trace context for Issue #155)
	s.ctx, s.cancel = context.WithCancel(ctx)

	// Create adaptive worker pool if not provided
	if s.pool == nil {
		poolConfig := &AdaptiveWorkerPoolConfig{
			MaxWorkers:     s.config.Workers,
			EnableAdaptive: true,
		}
		s.pool = NewAdaptiveWorkerPool(s.ctx, poolConfig)
	}

	// Start main dispatcher goroutine
	s.wg.Add(1)
	go s.dispatcher(s.ctx)

	return nil
}

// Stop stops the direct uploader stage
func (s *DirectUploaderStage) Stop() error {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
	if s.pool != nil {
		s.pool.Stop()
	}
	return nil
}

// dispatcher reads jobs and submits files to worker pool
func (s *DirectUploaderStage) dispatcher(ctx context.Context) {
	defer s.wg.Done()
	defer close(s.output)

	for {
		select {
		case <-ctx.Done():
			return
		case job, ok := <-s.input:
			if !ok {
				// Input closed, wait for all workers to finish
				s.pool.Wait()
				return
			}

			// Process each file in the chunk independently
			var (
				fileWg   sync.WaitGroup
				jobErr   error
				jobErrMu sync.Mutex
				// #694: bytes this job actually uploaded. waitForCompletion builds
				// Result.TotalBytes by summing job.ArchiveSize, which only the archiver
				// ever set — so every direct-upload cycle reported bytes=0 after moving
				// real data, and the heartbeat's bytes field was useless for exactly the
				// small-file workloads this fast path exists for. Counted per file on
				// success rather than summed from the chunk, so a partial failure does not
				// claim bytes that never landed.
				jobBytes int64
			)
			for _, file := range job.Chunk.Files {
				// Create a copy of job for each file to avoid race conditions
				fileCopy := file
				class := s.fileStorageClass(job.Chunk.PreAssignedTier, fileCopy)
				fileWg.Add(1)
				s.submitFileUpload(ctx, fileCopy, class, &fileWg, func(storedIn types.StorageClass, stored int64, err error) {
					// #1766: a file that vanished, was replaced, or changed
					// during each of its PUTs is left out; the job stores the
					// rest.
					if sk, ok := skipFor(fileCopy, err); ok {
						job.noteSkipped(fileCopy, sk)
						return
					}
					if err != nil {
						jobErrMu.Lock()
						if jobErr == nil {
							jobErr = err
						}
						jobErrMu.Unlock()
						return
					}
					// #1822 review round 1: the bytes the object holds, which the
					// manifest records (#1015), not the scan's size. A file that
					// changed size after the scan left the budget ledger and
					// Result.TotalBytes at the scan's figure.
					atomic.AddInt64(&jobBytes, stored)
					job.addStored(storedIn, stored, stored, 1) // #1497: per file under --auto-tier; #1702: the object holds it as it is
				})
			}

			// Wait for all files in this job to complete
			fileWg.Wait()
			job.Error = jobErr
			job.ArchiveSize.Store(atomic.LoadInt64(&jobBytes))

			// Mark job as processed and send to output
			s.jobsProcessed.Add(1)

			// Send job to output (non-blocking)
			select {
			case s.output <- job:
			case <-ctx.Done():
				return
			}
		}
	}
}

// fileStorageClass is the class file's direct object is stored in. A direct
// object holds one file, so the chunk rule (selectStorageClass) applies to that
// file alone (#1014): the chunk's pre-assigned tier, else the TierSelector's
// pick for the file, else the configured class.
func (s *DirectUploaderStage) fileStorageClass(preAssigned types.StorageClass, file chunking.File) types.StorageClass {
	return selectStorageClass(s.config.StorageClass, s.config.TierSelector, preAssigned, []chunking.File{file})
}

// storedClass is the class of the object a resumed upload skips for file,
// which this run keys at key, given rule, the class this run picks for it
// (#1497; see StoredClass).
func (s *DirectUploaderStage) storedClass(ctx context.Context, file chunking.File, key string,
	rule types.StorageClass) types.StorageClass {
	if s.config.StoredClass == nil {
		return rule
	}
	return s.config.StoredClass(ctx, file, key, rule)
}

// submitFileUpload submits a single file upload, stored in class, to the worker
// pool. onDone is called after the worker completes, with the class the file's
// object is in and the bytes it holds (storeFile), and the upload error (nil
// on success).
func (s *DirectUploaderStage) submitFileUpload(ctx context.Context, file chunking.File, class types.StorageClass,
	wg *sync.WaitGroup, onDone func(types.StorageClass, int64, error)) {
	err := s.pool.Submit(func(workerCtx context.Context) error {
		defer wg.Done()
		storedIn, stored, uploadErr := s.storeFile(workerCtx, file, class)
		onDone(storedIn, stored, uploadErr)
		if _, skipped := skipFor(file, uploadErr); skipped {
			return nil // #1766: left out, not failed
		}
		return uploadErr
	})

	if err != nil {
		// If submission failed, still decrement WaitGroup
		wg.Done()
		onDone("", 0, err)
		// Log error but continue processing other files
		s.mu.Lock()
		s.stats.JobsFailed++
		s.mu.Unlock()
	}
}

// uploadFile uploads a single file to S3 in storage class class.
func (s *DirectUploaderStage) uploadFile(ctx context.Context, file chunking.File, class types.StorageClass) error {
	_, _, err := s.storeFile(ctx, file, class)
	return err
}

// storeFile is uploadFile, returning the class the file's object is in: class,
// or, for a file a resumed upload finds the interrupted run stored, the class
// that run stored it in (#1497). It returns the bytes the object holds too
// (#1822 review round 1): those sent, which the manifest records (#1015), or,
// for a file the interrupted run stored, the size its entry records, which
// the scan's matches (storedDirectFile).
func (s *DirectUploaderStage) storeFile(ctx context.Context, file chunking.File, class types.StorageClass) (types.StorageClass, int64, error) {
	startTime := time.Now()

	// #1047: refuse before sending. A file over the single-PUT limit used to be
	// sent in full before S3 rejected it.
	if file.Size > MaxSinglePutSize {
		return "", 0, errTooLargeForDirect(file.Path, file.Size)
	}

	// Build S3 key
	s3Key := s.buildS3Key(file.Path)
	if err := s.claimKey(s3Key, file.Path); err != nil {
		return "", 0, err
	}

	// #1318: a resumed upload doesn't send a file the interrupted run stored.
	// Its manifest entry, carried over from the partial manifest, stays as it
	// was recorded.
	if s.config.Stored != nil {
		stored, err := s.config.Stored(ctx, file, s3Key)
		if err != nil {
			return "", 0, err
		}
		if stored {
			s.filesSkipped.Add(1)
			return s.storedClass(ctx, file, s3Key, class), file.Size, nil // #1497
		}
	}

	// Open the file through a root anchored at the source dir so a path swapped
	// to a symlink after scanning can't redirect the read outside the tree
	// (CSH-SEC-001).
	f, err := openContainedSourceFile(ctx, s.config.SourcePath, file.Path, scannedID(file), s.config.mounts)
	if err != nil {
		err = fmt.Errorf("failed to open file %s: %w", file.Path, err)
		if sk, ok := skipFor(file, err); ok { // #1766: vanished or replaced
			return "", 0, &skippedFileError{file: sk}
		}
		return "", 0, err
	}
	defer func() {
		_ = f.Close()
	}()

	// #1338: noted before the PUT, so cleanup also deletes an object S3 stored
	// for a PUT this run then counted as failed.
	s.noteSent(s3Key)
	answers := s.answersOf(s3Key) // #2880 review, round 7

	// Upload with retries
	var lastErr error
	// #2311: the object the PUTs may have left at s3Key. Each PUT S3 didn't
	// refuse may have replaced it, and one it refused leaves it as it was.
	var left *skippedObject
	for attempt := 0; attempt < s.config.MaxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", 0, ctx.Err()
			case <-time.After(s.config.RetryDelay):
			}
		}

		sent, stored, err := s.putFile(withWriteAnswers(ctx, answers), f, file, s3Key, class)
		if stored != nil {
			left = stored
		}
		if err != nil {
			lastErr = err
			continue
		}
		s.noteStored(s3Key)
		// #3170: a direct file records the ETag S3 gave its PUT (#2700),
		// which FromJSON requires of it. S3 gives one for every PUT, so none
		// comes of an endpoint that drops it: nothing is recorded as stored,
		// and no retry is sent, which gets none either. A resume sends it.
		if !manifest.ETagGiven(sent.etag) {
			return "", 0, noETagError(s.config.Bucket, s3Key, file.Path)
		}

		// Record what was sent in the manifest: the key, the checksum of the
		// bytes sent (when enabled), and their size and modification time (#1015).
		// #1628: in one call. Three, the mode last, let a partial-manifest save
		// between them record the file as stored with no mode, which a resume
		// kept and restore applied as 0644.
		if s.config.ManifestBuilder != nil {
			s.config.ManifestBuilder.RecordDirect(file.Path, manifest.DirectFileRecord{
				S3Key: s3Key, Checksum: sent.checksum, ContentHash: sent.contentHash,
				Size: sent.size, ModTime: sent.modTime, Mode: sent.mode, ETag: sent.etag,
			})
		}
		if s.config.OnFileStored != nil {
			s.config.OnFileStored()
		}

		// Success
		s.filesProcessed.Add(1)
		s.bytesProcessed.Add(sent.size)
		s.pool.AddBytes(sent.size) // For throughput monitoring

		s.mu.Lock()
		s.stats.JobsProcessed++
		s.stats.BytesProcessed += sent.size
		s.stats.TotalTime += time.Since(startTime)
		if s.stats.JobsProcessed > 0 {
			s.stats.AverageTime = s.stats.TotalTime / time.Duration(s.stats.JobsProcessed)
		}
		s.mu.Unlock()

		s.warnChangedSize(file, sent.size)
		return class, sent.size, nil
	}

	// #1766: a file that changed during each PUT is left out. Its PUTs may
	// have stored an object of it that no manifest will name; the run deletes
	// it once its manifest is stored, or counts it in Undeleted
	// (deleteSkippedObjects). #2311: whichever PUT stored it. Taken from the
	// last PUT alone, a torn object the first PUT stored was neither deleted
	// nor counted when the later ones failed: S3 refused them over plain HTTP
	// (BadDigest: the file changed while they were sent), or, over TLS, S3
	// stored the changed body and the check after the PUT failed it (#2602).
	var changed *sentChangedError
	if errors.As(lastErr, &changed) {
		sk := SkippedFile{Path: file.Path, Reason: SkipChanged,
			Detail: fmt.Sprintf("%s, on each of its %d uploads", changed.msg, s.config.MaxRetries), object: left}
		return "", 0, &skippedFileError{file: sk}
	}
	return "", 0, fmt.Errorf("upload failed after %d attempts for %s: %w", s.config.MaxRetries, file.Path, lastErr)
}

// sentChangedError is putFile's error for a file that changed while its PUT
// read it (#1015). What S3 may have stored of it, which may be torn, is the
// object putFile returns with it.
type sentChangedError struct {
	msg string // what changed, without the advice Error adds
}

func (e *sentChangedError) Error() string { return e.msg + "; upload it again" }

// sentFile is what one successful direct PUT sent.
type sentFile struct {
	checksum    string // SHA-256 of the bytes sent; "" when checksums are off
	contentHash string // MD5 of the same bytes, for DVC (#987); "" likewise
	size        int64
	modTime     time.Time
	mode        uint32 // Unix mode bits, as a tar header records them (#1241)
	etag        string // the ETag S3 returned for the PUT (#2700); "" when it returned none
}

// putFile sends f as it is now and reports what was sent (#1015). The size and
// modification time come from a stat taken just before the PUT, the body is
// bounded to that size, and the checksum is taken from the bytes the SDK read
// for the request rather than from an earlier pass, which a change in between
// left describing other bytes. A stat after the PUT that differs in size,
// modification time or status change time (#2235 item 5; on Windows since
// #2418, but on a volume that keeps none) means
// the file changed while it was read; that attempt fails, so the caller sends
// it again.
//
// #2311: it returns, too, whatever the error, the object the PUT may have
// left at s3Key: one S3 stored, or may have, as the PUT failed without S3
// refusing it (WriteRefused). It is nil when no PUT was sent or S3 refused
// it, which leaves what an earlier PUT stored there as it was. #3153: S3
// refused each attempt of it, or never got one (writeAnswers.mayHaveStored).
func (s *DirectUploaderStage) putFile(ctx context.Context, f *os.File, file chunking.File, s3Key string,
	class types.StorageClass) (sentFile, *skippedObject, error) {
	before, err := changetime.Stat(f) // #2418: with its change time on Windows too
	if err != nil {
		return sentFile{}, nil, fmt.Errorf("stat %s: %w", file.Path, err)
	}
	size := before.Size()
	if size > MaxSinglePutSize { // grew past the limit since the scan (#1047)
		return sentFile{}, nil, errTooLargeForDirect(file.Path, size)
	}
	section := io.NewSectionReader(f, 0, size)
	var body io.ReadSeeker = section
	var hasher *sentBytesHasher
	if s.config.FileChecksums {
		hasher = &sentBytesHasher{r: section, h: sha256.New(), md5: md5.New()} //nolint:gosec // DVC's content hash, not a security use // nosemgrep: go.lang.security.audit.crypto.use_of_weak_crypto.use-of-md5 -- DVC protocol hash, not security
		body = hasher
	}

	input := &s3.PutObjectInput{
		Bucket:        aws.String(s.config.Bucket),
		Key:           aws.String(s3Key),
		Body:          body, // seekable, so the SDK can sign it and rewind on retry
		ContentLength: aws.Int64(size),
		StorageClass:  class, // #1014: per file under --auto-tier
		// #1077: a direct object is data, so with --tag-chunks lifecycle
		// templates tier it too.
		Tagging: chunkTagging(s.config.TagChunks),
		// #1037: no cargoship-file-path. It held the file's absolute local
		// path, which nothing reads, and it exposed every name to anyone who
		// can HeadObject. The manifest records the path.
		Metadata: map[string]string{
			"cargoship-mode":      "direct",
			"cargoship-file-size": strconv.FormatInt(size, 10),
		},
	}
	if s.config.SSEKMSKeyID != "" {
		input.ServerSideEncryption = types.ServerSideEncryptionAwsKms
		input.SSEKMSKeyId = aws.String(s.config.SSEKMSKeyID)
	}
	// #2880 review, round 7: each attempt reports how S3 answered it, to
	// the writeAnswers on ctx. Round 8: a putFile that failed before this
	// sent nothing.
	answers := writeAnswersOf(ctx)
	answers.call()
	since := answers.unsureAttempts()
	out, putErr := s.config.S3Client.PutObject(ctx, input, recordWriteAnswers)
	// #1766: a refused PUT stored nothing; any other may have stored the
	// bytes it sent. #3153: refused at each attempt, the SDK's retries
	// included. Taken from the last attempt's error, a PUT whose first
	// attempt's answer was lost, and whose retry S3 refused, was taken to
	// have stored nothing, though S3 can store that attempt, and nothing
	// then deleted or counted its object.
	var left *skippedObject
	if answers.mayHaveStored(since, putErr) {
		left = &skippedObject{key: s3Key, class: class, size: size}
	}

	after, err := changetime.Stat(f)
	if err != nil {
		if putErr != nil {
			return sentFile{}, left, putErr
		}
		return sentFile{}, left, fmt.Errorf("stat %s after upload: %w", file.Path, err)
	}
	// #2235 item 5: and its status change time, as the chunk path's check
	// does (checkUnchanged, #2200), on Windows too since #2418. A same-size rewrite
	// in place whose writer set the mtime back passed the size and the mtime,
	// so its torn bytes were stored, with their own checksum.
	if after.Size() != size || !after.ModTime().Equal(before.ModTime()) ||
		!statusChangeTime(after).Equal(statusChangeTime(before)) {
		// #1766: and a PUT that failed, too. S3 refuses a body that changed
		// as it was sent when its checksum no longer matches (BadDigest),
		// so the change is what failed it. That is over plain HTTP, where
		// the SDK takes the checksum before it sends the body. Over TLS it
		// sends a trailing checksum of the bytes as they are sent, so S3
		// stores the changed body: only this check catches it (#2602).
		return sentFile{}, left, &sentChangedError{msg: fmt.Sprintf(
			"%s changed while it was being uploaded (%s, became %s)", file.Path, describeStat(before), describeStat(after))}
	}
	if putErr != nil {
		return sentFile{}, left, putErr
	}
	sent := sentFile{size: size, modTime: before.ModTime(), mode: manifest.UnixModeBits(before.Mode())}
	if out != nil {
		sent.etag = aws.ToString(out.ETag) // #2700
	}
	if hasher != nil {
		sum, ok := hasher.sum(size)
		if !ok {
			return sentFile{}, left, fmt.Errorf("%s: the upload did not read the file once in full (%d of %d bytes hashed); upload it again",
				file.Path, hasher.n, size)
		}
		sent.checksum = sum
		sent.contentHash = hasher.contentHash()
	}
	return sent, left, nil
}

// sentBytesHasher hashes the bytes read from a seekable upload body. The SDK can
// read a body more than once (to sign it, to checksum it, to retry), rewinding
// to the start before each pass, so the hash restarts on every rewind. Once the
// PUT returns, it covers the pass that was sent (#1015). The MD5 for DVC, when
// set, is taken in the same pass (#987).
type sentBytesHasher struct {
	r      io.ReadSeeker
	h      hash.Hash
	md5    hash.Hash // optional
	n      int64     // bytes hashed since the last rewind
	pos    int64     // current offset in r
	broken bool      // a read since the last rewind didn't continue where the hashed bytes end
}

// Read reads from the body and hashes what it returns.
func (s *sentBytesHasher) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		if s.pos != s.n {
			s.broken = true
		}
		s.h.Write(p[:n])
		if s.md5 != nil {
			s.md5.Write(p[:n])
		}
		s.n += int64(n)
		s.pos += int64(n)
	}
	return n, err
}

// Seek seeks the body; seeking to the start restarts the hash.
func (s *sentBytesHasher) Seek(offset int64, whence int) (int64, error) {
	pos, err := s.r.Seek(offset, whence)
	if err != nil {
		return pos, err
	}
	s.pos = pos
	if pos == 0 {
		s.h.Reset()
		if s.md5 != nil {
			s.md5.Reset()
		}
		s.n, s.broken = 0, false
	}
	return pos, nil
}

// sum returns the digest of the last pass, and false unless that pass read the
// body once, in order, from the start to size.
func (s *sentBytesHasher) sum(size int64) (string, bool) {
	if s.broken || s.n != size {
		return "", false
	}
	return hex.EncodeToString(s.h.Sum(nil)), true
}

// contentHash returns the MD5 of the pass sum accepted, or "" when the hasher
// takes none.
func (s *sentBytesHasher) contentHash() string {
	if s.md5 == nil {
		return ""
	}
	return hex.EncodeToString(s.md5.Sum(nil))
}

// buildS3Key constructs the S3 key for a file, preserving its path relative to
// the source root so that two files with the same basename in different
// directories get distinct keys. Keying by basename alone (the old behavior)
// made same-basename files collide: the second upload overwrote the first and
// restore silently returned the survivor's bytes for both (#480). Falls back to
// the basename when no source root is set or the file lies outside it.
//
// #591: the key is isolated under uploads/<uploadID>/ (matching the chunked
// path's layout) so two uploads of the same relative path to the same
// bucket/prefix — across hosts, or one host re-uploading a changed tree — no
// longer resolve to the same object key and silently overwrite each other.
// Without the segment, restoring an older upload's manifest fetched the newer
// upload's bytes. When UploadID is empty (unit tests), the pre-#591 flat layout
// is kept; restore is unaffected either way because it resolves the manifest's
// stored FileEntry.S3Key, and ResolveObjectKey is idempotent for both shapes.
//
// #1020: the files sit one level down, under uploads/<uploadID>/files/, so no
// source file can take a key CargoShip writes for itself. At uploads/<id>/ a
// root-level manifest.json.gz was overwritten by the manifest,
// manifest.partial.json.gz was deleted with the partial manifest, and a
// manifest.encrypted.json[.gz] made readers try to decrypt the user's file.
// Uploads written before this keep their keys and still restore (readers use
// the recorded S3Key).
//
// #2052: the prefix is joined as the upload's manifests and chunks join it
// (manifest.UploadKey, objectKeyFor), not path.Join-ed. A prefix keeps an
// interior "//", or a "." or ".." segment, as typed (s3://b/x//y gives x//y),
// and path.Join collapsed it, so the files landed under x/y/uploads/<id>/,
// apart from the manifest at x//y/uploads/<id>/: a resume's sweep, `budget
// reconcile` and the transfer-mode listing never saw them. A file stored
// before this keeps its key; the readers find it there (manifest
// ResolveObjectKey), and a resume skips it (storedDirectFile).
func (s *DirectUploaderStage) buildS3Key(filePath string) string {
	relPath := filepath.Base(filePath)
	if s.config.SourcePath != "" {
		if rel, err := filepath.Rel(s.config.SourcePath, filePath); err == nil &&
			rel != "" && !relEscapesRoot(rel) && !filepath.IsAbs(rel) {
			relPath = rel
		}
	}
	// S3 keys are always slash-separated, regardless of host OS.
	relPath = filepath.ToSlash(relPath)

	if s.config.UploadID == "" {
		return objectKeyFor(manifest.NormalizePrefix(s.config.Prefix), relPath)
	}
	return manifest.UploadKey(s.config.Prefix, s.config.UploadID, DirectFilesSegment+"/"+relPath)
}

// relEscapesRoot reports whether rel, a path filepath.Rel returned, leaves the
// directory it is relative to: it is ".." or starts with a ".." segment. A name
// that only starts with two dots, such as the "..data" directory of a
// Kubernetes ConfigMap mount, stays inside. Testing the prefix ".." alone took
// "..data/x.txt" for a path outside the source root, so it was keyed by its
// basename, on the key "x.txt" has (#1335).
func relEscapesRoot(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// claimKey records that this upload stores path at key, and refuses a key
// another file of the upload already holds (#1335). Each file has its own key,
// so a second file on one key could only overwrite the first: the upload would
// report both stored while S3 kept one of them. The refusal comes before the
// second file's PUT. Claiming the same file again is allowed.
func (s *DirectUploaderStage) claimKey(key, path string) error {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	if s.keys == nil {
		s.keys = make(map[string]string)
	}
	if other, ok := s.keys[key]; ok && other != path {
		return fmt.Errorf("refusing to store %s: %s is already stored at s3 key %s in this upload, "+
			"and storing both there would overwrite one with the other (#1335)", path, other, key)
	}
	s.keys[key] = path
	return nil
}

// Process processes a single job (not used in direct mode, kept for interface compatibility)
func (s *DirectUploaderStage) Process(ctx context.Context, job *Job) error {
	// Direct uploader processes files individually in dispatcher
	// This method is kept for Stage interface compatibility
	return nil
}

// Stats returns stage statistics
func (s *DirectUploaderStage) Stats() StageStats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := s.stats
	stats.JobsProcessed = s.jobsProcessed.Load()
	stats.BytesProcessed = s.bytesProcessed.Load()
	stats.ActiveWorkers = s.pool.GetWorkerCount()

	// Add custom metadata
	stats.Metadata = map[string]interface{}{
		"files_uploaded":  s.filesProcessed.Load(),
		"files_skipped":   s.filesSkipped.Load(),
		"worker_count":    s.pool.GetWorkerCount(),
		"throughput_mbps": float64(s.pool.GetThroughput()) / (1024 * 1024),
	}

	return stats
}

// GetUploadedFiles returns total files uploaded
func (s *DirectUploaderStage) GetUploadedFiles() int64 {
	return s.filesProcessed.Load()
}

// GetSkippedFiles returns how many files a resumed upload didn't send because
// the interrupted run had stored them (#1318).
func (s *DirectUploaderStage) GetSkippedFiles() int64 {
	return s.filesSkipped.Load()
}

// noteSent records that this run sends a PUT for key.
func (s *DirectUploaderStage) noteSent(key string) {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	s.sent = append(s.sent, key)
}

// SentKeys returns the full object key of every file this run sent a PUT for,
// stored or not. A file a resumed run skipped as already stored isn't listed.
// A failed upload's cleanup deletes them (#1338).
func (s *DirectUploaderStage) SentKeys() []string {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	return append([]string(nil), s.sent...)
}

// noETagError is the failure of the upload of path, whose PUT to key in
// bucket S3 answered as stored with no ETag (#3170).
func noETagError(bucket, key, path string) error {
	return fmt.Errorf("S3 gave no ETag for the PUT of s3://%s/%s, the object of %s, so a resume can't tell it "+
		"from an object stored over it since (#2700), and it isn't recorded as stored. S3 gives one for every PUT; "+
		"an endpoint in front of S3 that drops the ETag header, as a proxy or an S3-compatible store may, has to "+
		"pass it on. A resume of this upload sends the file again", bucket, key, path)
}

// noteStored records that S3 answered a PUT of key, which noteSent noted,
// as stored (#2880 review, round 6).
func (s *DirectUploaderStage) noteStored(key string) {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	if s.stored == nil {
		s.stored = map[string]bool{}
	}
	s.stored[key] = true
}

// unconfirmed reports whether this run sent a PUT for a file that S3 never
// answered as stored (#2880 review, round 6): one that failed, or whose
// response was lost, which S3 may store after a failed run's cleanup listed
// and deleted the key (#1628). Not one of which S3 holds nothing the run
// sent (writeAnswers.storesNothing): S3 refused each attempt of each write
// of it, with an error answer (round 7), or none went out (round 8). And
// one answered as stored after an attempt of it whose answer was lost
// (writeAnswers.lostAny, round 8), which S3 may store after the listing
// and delete too.
func (s *DirectUploaderStage) unconfirmed() bool {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	return slices.ContainsFunc(s.sent, func(k string) bool {
		a := s.answers[k]
		return !a.storesNothing() && (!s.stored[k] || a.lostAny())
	})
}

// answersOf is how S3 answered the PUTs of key, which noteSent noted, made
// at once (#2880 review, round 7).
func (s *DirectUploaderStage) answersOf(key string) *writeAnswers {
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

// GetUploadedBytes returns total bytes uploaded
func (s *DirectUploaderStage) GetUploadedBytes() int64 {
	return s.bytesProcessed.Load()
}

// GetWorkerCount returns current worker count
func (s *DirectUploaderStage) GetWorkerCount() int {
	return s.pool.GetWorkerCount()
}
