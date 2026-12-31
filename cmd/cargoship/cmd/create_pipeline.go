package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// NewCreatePipelineCmd creates a new command for uploading with the streaming pipeline
func NewCreatePipelineCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "upload SOURCE_DIR...",
		Short: "Upload directories to S3 using streaming pipeline",
		Long: `Upload directories to S3 using the streaming pipeline.

This is the tuning variant of 'cargoship upload' (see "upload vs. create upload"
at https://cargoship.app/guides/upload-vs-create-upload). It provides:
- Progress reporting while it runs
- Parallel uploads across several S3 prefixes (shards)
- No staging copy on local disk (data streams to S3)
- zstd compression
- Chunking and sharding of the files

Each SOURCE_DIR is uploaded as its own upload, with its own upload ID and
manifest, one after another; the first failure stops the run. Unless --workers
is set, worker counts are sized from the first directory. --resume and
--upload-id name a single upload, so they take exactly one SOURCE_DIR.`,
		Example: `  # Upload a directory with progress tracking
  cargoship create upload /path/to/data --bucket my-bucket

  # Upload with custom prefix
  cargoship create upload /path/to/data --bucket my-bucket --prefix backups/2025-12-05

  # Two directories: two uploads, each with its own upload ID and manifest
  cargoship create upload /data/run-1 /data/run-2 --bucket my-bucket

  # Quiet mode (no progress display)
  cargoship create upload /path/to/data --bucket my-bucket --quiet

  # JSON progress output (for scripts)
  cargoship create upload /path/to/data --bucket my-bucket --progress-format json`,
		Args:          cobra.MinimumNArgs(1),
		RunE:          createPipelineRunE,
		PreRunE:       createPipelinePreRunE,
		SilenceUsage:  true,
		SilenceErrors: false,
	}

	// S3 configuration flags
	cmd.Flags().String("bucket", "", "S3 bucket name (required)")
	cmd.Flags().String("prefix", "", "S3 key prefix (optional)")
	cmd.Flags().String("region", "", regionFlagUsage)
	cmd.Flags().String("storage-class", "STANDARD",
		"S3 storage class (STANDARD, INTELLIGENT_TIERING, GLACIER, etc.); the config file's storage.default_storage_class, when set, replaces this default")
	// #1459: the key upload and sync take, and the config file's
	// storage.kms_key_id as its default.
	cmd.Flags().String("kms-key-id", "",
		"AWS KMS key ID or ARN: data and manifests stored with SSE-KMS; default: the config file's storage.kms_key_id")

	// Progress and output flags
	cmd.Flags().Bool("quiet", false, "Disable progress display")
	cmd.Flags().String("progress-format", "tui",
		"Progress output: tui (a live line, on a terminal), text (a plain line every 5s), "+
			"json (stdout is one JSON result line per directory; everything else goes to stderr)")

	// Performance tuning flags
	cmd.Flags().Int("shards", 8, fmt.Sprintf("Number of S3 prefix shards for parallel uploads (1-%d)", maxCreateShards))
	cmd.Flags().Int("workers", 4, "Workers per stage (scanner, archiver, uploader). Unset, each stage's count is "+
		"chosen from the source's file count and size, or is 4 when the source can't be measured")
	// #2320: the help said "(default 4)", which is only the fallback.
	cmd.Flags().Lookup("workers").DefValue = "adaptive"
	// #1492: the default was 200, which nothing read, so every upload was
	// adaptive; 0 keeps that.
	cmd.Flags().Int64("chunk-size-mb", 0, fmt.Sprintf("Fixed chunk size in MB, %d-%d; 0 sizes chunks adaptively", minChunkSizeMB, maxChunkSizeMB))

	// Network tuning flags
	cmd.Flags().String("network-profile", "default", "Network tuning profile: default, aggressive, conservative")
	cmd.Flags().Bool("http2", true, "Enable HTTP/2")
	// #1651: it set HTTPTransportConfig.MaxConcurrentStreams, which the transport
	// never applies. Kept so a script that passes it doesn't break.
	cmd.Flags().Int("http2-max-streams", 250, "Max concurrent HTTP/2 streams per connection")
	_ = cmd.Flags().MarkDeprecated("http2-max-streams",
		"it has no effect: the HTTP/2 stream limit isn't settable on the transport create upload builds (#1651)")
	cmd.Flags().Int("max-idle-conns", 100,
		"Max connections per host, open and idle; 0 sets no limit on connections, and Go's 2 idle")
	cmd.Flags().Duration("idle-conn-timeout", 300*time.Second, "Idle connection timeout; 0 for no limit")

	// Resume capability flags (Issue #157)
	cmd.Flags().Bool("resume", false, "Resume a previous incomplete upload")
	cmd.Flags().String("upload-id", "", "Upload ID to resume (default: the newest interrupted upload of SOURCE_DIR under --prefix; an upload of another source is refused)")
	// #2201: every resume now checks that a chunk, or direct-mode file, it
	// skips is still in S3. Kept so a script that passes it doesn't break.
	cmd.Flags().Bool("skip-existing", false, "On resume, also require a skipped chunk's (or direct-mode file's) stored object to still exist in S3 at its recorded size (HeadObject check)")
	_ = cmd.Flags().MarkDeprecated("skip-existing",
		"every resume checks that a chunk or file it skips is still in S3 at its recorded size, and sends again one that isn't (#2201)")

	// Cleanup flags (Issue #158)
	cmd.Flags().Bool("cleanup-on-failure", true, "Automatically delete partial uploads on error")
	cmd.Flags().Bool("no-cleanup", false, "Disable automatic cleanup on failure (for debugging); not with --cleanup-on-failure")
	markExclusive(cmd, "cleanup-on-failure", "no-cleanup") // #2958: --no-cleanup won, silently; #3026

	// #1249: the budget options upload has.
	cmd.Flags().String("project", "",
		"Project ID the upload's volume and cost count against ('cargoship budget set <project>'); empty = the global ceiling only")
	cmd.Flags().Bool("ignore-budget", false,
		"Skip the pre-upload budget/volume cap check, including the refusal when the budget store can't be loaded (#1249, #1078)")

	// Mark required flags
	_ = cmd.MarkFlagRequired("bucket")

	return cmd
}

// The --chunk-size-mb range (#1492): S3's 5 MB multipart part minimum, which
// the chunker won't go under, and the 5 GB it caps a chunk at.
const (
	minChunkSizeMB = 5
	maxChunkSizeMB = 5120
)

// maxCreateShards is the largest --shards (#1440), as for upload's
// --shard-count.
const maxCreateShards = 32

func createPipelinePreRunE(cmd *cobra.Command, args []string) error {
	// #1017: each directory is its own upload, and --resume / --upload-id name
	// one upload, so they can't apply to several directories. #1834: set to a
	// value that asks for nothing (--resume=false, --upload-id ""), they don't.
	if len(args) > 1 && len(askingFlags(cmd, "resume", "upload-id")) > 0 {
		return fmt.Errorf("%w: --resume and --upload-id resume one upload, so they take exactly one SOURCE_DIR (got %d)",
			ErrUsage, len(args))
	}
	// #1648: --upload-id and --skip-existing are read only when the upload
	// resumes, so without --resume the run was a new upload under a new ID.
	// #1834: only a value that asks for something counts: --skip-existing=false
	// and --upload-id "" ask for nothing, as a new upload does.
	if resuming, _ := cmd.Flags().GetBool("resume"); !resuming {
		if err := flagsApplyOnly(cmd, "with --resume", askingFlags(cmd, "upload-id", "skip-existing")...); err != nil {
			return err
		}
	}
	// #1624 review: an ID that can't name a resume state (#921) failed with
	// exit 1 once the bucket had been reached.
	if id, _ := cmd.Flags().GetString("upload-id"); id != "" {
		if err := resume.ValidateUploadID(id); err != nil {
			return fmt.Errorf("%w: --upload-id: %w", ErrUsage, err)
		}
	}
	// #1461: a negative count panicked in make(chan) once the upload began.
	if w, _ := cmd.Flags().GetInt("workers"); cmd.Flags().Changed("workers") && w < 1 {
		return fmt.Errorf("%w: --workers must be at least 1 (got %d)", ErrUsage, w)
	}
	// #1464: a negative count panicked (makeslice) once the upload began, and
	// 0 ran with 8. #1440: every count from 1 up was taken, though the
	// pipeline makes a channel and two upload workers for each shard;
	// upload's --shard-count stops at 32 too.
	if n, _ := cmd.Flags().GetInt("shards"); n < 1 || n > maxCreateShards {
		return fmt.Errorf("%w: --shards must be 1-%d (got %d)", ErrUsage, maxCreateShards, n)
	}

	// Validate source directories exist
	for _, dir := range args {
		// #1359: a link is followed, but one that doesn't resolve to a
		// directory is refused, naming where it points.
		if _, err := manifest.ResolveSourceRoot(dir); err != nil {
			return err
		}
		info, err := os.Stat(dir) // as given, so an empty path fails
		if err != nil {
			return fmt.Errorf("source directory %s: %w", dir, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("source path %s is not a directory", dir)
		}
	}

	// Validate bucket name. PreRunE runs before cobra's required-flag check,
	// so this is the one that reports a missing --bucket (#1463).
	bucket, _ := cmd.Flags().GetString("bucket")
	if bucket == "" {
		return fmt.Errorf("%w: --bucket is required", ErrUsage)
	}

	// #1492: a size the chunker can use, or 0 (adaptive).
	if mb, _ := cmd.Flags().GetInt64("chunk-size-mb"); mb != 0 && (mb < minChunkSizeMB || mb > maxChunkSizeMB) {
		return fmt.Errorf("%w: --chunk-size-mb must be 0 (adaptive) or %d-%d, got %d", ErrUsage, minChunkSizeMB, maxChunkSizeMB, mb)
	}
	if err := validateCreateUploadNumbers(cmd); err != nil { // #1651
		return err
	}

	// Validate progress format
	progressFormat, _ := cmd.Flags().GetString("progress-format")
	validFormats := map[string]bool{"tui": true, "json": true, "text": true}
	if !validFormats[progressFormat] {
		return fmt.Errorf("%w: invalid --progress-format %q (must be tui, json, or text)", ErrUsage, progressFormat)
	}

	// #1463: a class S3 doesn't have reached PutObject.
	storageClass, _ := cmd.Flags().GetString("storage-class")
	if _, err := validateStorageClassFlag(storageClass); err != nil {
		return err
	}

	return nil
}

// createPipelineRunE runs create upload. #1461: with --progress-format json,
// stdout carries the result lines only. The run's own output, the pipeline's
// included, goes to stderr, as upload --json sends it (#1279); it used to
// print its emoji lines ahead of the JSON.
func createPipelineRunE(cmd *cobra.Command, args []string) error {
	results := cmd.OutOrStdout()
	if f, _ := cmd.Flags().GetString("progress-format"); f != "json" {
		return runCreateUpload(cmd, args, results)
	}
	realStdout := os.Stdout
	os.Stdout = os.Stderr
	cmd.SetOut(cmd.ErrOrStderr())
	defer func() { // restored by defer, so a panic can't leave stdout on stderr
		cmd.SetOut(results)
		os.Stdout = realStdout
	}()
	return runCreateUpload(cmd, args, results)
}

// newDirPipeline is how create upload sets up each directory's pipeline:
// pipeline.NewPipeline, which a test swaps to fail one (#2038 review round 2).
var newDirPipeline = pipeline.NewPipeline

// dirPipelines is create upload's pipelines, one for each directory, made
// in turn (#3155 review, round 3): each holds the lock of its upload's runs
// on this machine (#3137) until the next is made, past what the command does
// once its run returns, as a refused version's delete, and the last until
// close. So no lock outlives its directory's upload by more than that.
type dirPipelines struct{ open *pipeline.Pipeline }

// next closes the previous directory's pipeline, which is done with, and
// makes cfg's (newDirPipeline).
func (d *dirPipelines) next(cfg *pipeline.PipelineConfig) (*pipeline.Pipeline, error) {
	_ = d.open.Close()
	p, err := newDirPipeline(cfg)
	d.open = p
	return p, err
}

// close closes the last directory's pipeline.
func (d *dirPipelines) close() {
	_ = d.open.Close()
}

// runCreateUpload is create upload, writing each directory's JSON result
// line, under --progress-format json, to results.
func runCreateUpload(cmd *cobra.Command, args []string, results io.Writer) (retErr error) {
	// #1898: the command's context, which each directory's run (below) is
	// cancelled through. It was context.Background(), with no signal handling.
	ctx := cmd.Context()
	if ctx == nil { // the command was not run through Execute
		ctx = context.Background()
	}

	// Get flags
	bucket, _ := cmd.Flags().GetString("bucket")
	prefix, _ := cmd.Flags().GetString("prefix")
	if err := rootDetourPrefix("--prefix", prefix, prefix, "no --prefix"); err != nil { // #2095 item 4
		return err
	}
	// #1118: keys are built from one prefix form (#1012). "--prefix /p" stored
	// objects at "/p/uploads/…" while the manifest went to "p/uploads/…".
	prefix = manifest.NormalizePrefix(prefix)
	region, _ := cmd.Flags().GetString("region")
	// #1532: the config file's storage.default_storage_class is the
	// --storage-class default, as in upload and sync (#989); it was ignored
	// here, so the data went out in STANDARD. S3's spelling (#1463).
	settings := userSettings()
	storageClass, _ := cmd.Flags().GetString("storage-class")
	storageClass, err := writerStorageClass(cmd, storageClass, settings)
	if err != nil {
		return err
	}
	quiet, _ := cmd.Flags().GetBool("quiet")
	progressFormat, _ := cmd.Flags().GetString("progress-format")
	shardCount, _ := cmd.Flags().GetInt("shards")
	workers, _ := cmd.Flags().GetInt("workers")
	chunkSizeMB, _ := cmd.Flags().GetInt64("chunk-size-mb")
	networkProfile, _ := cmd.Flags().GetString("network-profile")
	enableHTTP2, _ := cmd.Flags().GetBool("http2")
	maxIdleConns, _ := cmd.Flags().GetInt("max-idle-conns")
	idleConnTimeout, _ := cmd.Flags().GetDuration("idle-conn-timeout")
	resumeMode, _ := cmd.Flags().GetBool("resume")
	uploadID, _ := cmd.Flags().GetString("upload-id")
	cleanupOnFailure, _ := cmd.Flags().GetBool("cleanup-on-failure")
	noCleanup, _ := cmd.Flags().GetBool("no-cleanup")

	// Handle --no-cleanup flag (--cleanup-on-failure, which defaults to true,
	// can't be given with it)
	if noCleanup {
		cleanupOnFailure = false
	}

	// #1459: the config file's storage.kms_key_id is the --kms-key-id default,
	// and security.require_encryption refuses a run without a key, as in
	// upload and sync (#989). Both used to be ignored here, so the data went
	// out under the bucket's default encryption and the command exited 0.
	kmsKeyID, _ := cmd.Flags().GetString("kms-key-id")
	if !cmd.Flags().Changed("kms-key-id") && settings.KMSKeyID != "" {
		kmsKeyID = settings.KMSKeyID
	}
	// #1624 review: a resume is checked once it has taken the upload's key,
	// below, so a keyless resume of an upload that has one isn't refused. One
	// with a key already is checked here too, before any request (round 2).
	if !resumeMode || kmsKeyID != "" {
		if err := requireEncryption(settings, kmsKeyID, "create upload"); err != nil {
			return err
		}
	}
	// #2318 review round 4: a resume is checked on the class it keeps, below,
	// as is a new upload a resume starts instead.
	policyClass := storageClass
	if resumeMode {
		policyClass = ""
	}
	if err := refuseFilePolicies(settings, "upload", policyClass); err != nil { // #2318: --ignore-budget too, before any request
		return err
	}

	// Build HTTP transport configuration based on network profile and flags
	var httpConfig *cargoconfig.HTTPTransportConfig
	switch networkProfile {
	case "aggressive":
		httpConfig = cargoconfig.AggressiveHTTPTransportConfig()
	case "conservative":
		httpConfig = cargoconfig.ConservativeHTTPTransportConfig()
	case "default":
		httpConfig = cargoconfig.DefaultHTTPTransportConfig()
	default:
		// #1464: any other name ran with the default profile, unannounced.
		return fmt.Errorf("%w: --network-profile %q: must be default, aggressive or conservative", ErrUsage, networkProfile)
	}

	// Apply CLI flag overrides
	if cmd.Flags().Changed("http2") {
		httpConfig.EnableHTTP2 = enableHTTP2
	}
	if cmd.Flags().Changed("max-idle-conns") {
		httpConfig.MaxIdleConnsPerHost = maxIdleConns
		httpConfig.MaxConnsPerHost = maxIdleConns
	}
	if cmd.Flags().Changed("idle-conn-timeout") {
		httpConfig.IdleConnTimeout = idleConnTimeout
	}

	// #986: --region, else AWS_REGION / the profile, else the bucket's region.
	awsCfg, err := loadAWSConfig(ctx, region, bucket)
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}
	region = awsCfg.Region

	// Create S3 client with optimized HTTP transport
	s3Client, err := cargoconfig.GetOrCreateS3Client(ctx, bucket, region, fileProfile(settings), httpConfig) // #989
	if err != nil {
		return fmt.Errorf("failed to create S3 client: %w", err)
	}

	// Verify bucket exists and is accessible
	_, err = s3Client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: &bucket,
	})
	if err != nil {
		return fmt.Errorf("bucket %s is not accessible: %w", bucket, err)
	}
	region = cargoconfig.ClientBucketRegion(s3Client, bucket) // #986: after any redirect

	// Get absolute paths for all source directories. #1359: a source that is a
	// symbolic link to a directory is followed, as upload follows it; the
	// manifest records the link as source_link.
	var sourceDirs, sourceLinks []string
	for _, dir := range args {
		root, err := manifest.ResolveSourceRoot(dir)
		if err != nil {
			return err
		}
		sourceDirs = append(sourceDirs, root.Resolved)
		sourceLinks = append(sourceLinks, root.Link())
	}

	// #1249: the pre-write cap gate upload has (#629). create upload made no
	// budget call, so it ran past every project and global cap. The whole run
	// is checked before the first directory, so a refused run writes nothing.
	// A budget store that can't be loaded refuses it (#1078); --ignore-budget
	// skips the check. The caps are checked once the pipeline config is built,
	// below.
	projectID, _ := cmd.Flags().GetString("project")
	ignoreBudget, _ := cmd.Flags().GetBool("ignore-budget")
	var costMgr *cost.Manager
	if !ignoreBudget {
		if costMgr, err = loadBudgetGate(ctx, cmd.ErrOrStderr(), "upload"); err != nil {
			return err
		}
	}

	// Apply adaptive worker scaling if --workers not explicitly set
	scannerWorkers := workers
	archiverWorkers := workers
	uploaderWorkers := workers

	// #1254: --quiet silences these too; the warning still prints.
	out := cmd.OutOrStdout() // stderr under --progress-format json (#1461)
	if !cmd.Flags().Changed("workers") {
		// --workers flag NOT provided, use adaptive scaling
		if !quiet {
			_, _ = fmt.Fprintln(out, "🔍 Analyzing workload for optimal worker configuration...")
		}

		fileCount, totalSize, err := pipeline.EstimateWorkload(cmd.Context(), sourceDirs[0])
		if err != nil {
			// Non-fatal: fall back to defaults if estimation fails
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: Workload estimation failed, using default workers: %v\n", err)
		} else {
			optimal := pipeline.CalculateOptimalWorkers(fileCount, totalSize)
			scannerWorkers = optimal.Scanner
			archiverWorkers = optimal.Archiver
			uploaderWorkers = optimal.Uploader

			if !quiet {
				_, _ = fmt.Fprintf(out, "📊 Workload: %s files, %s total\n",
					humanize.Comma(fileCount),
					humanize.Bytes(uint64(totalSize)))
				_, _ = fmt.Fprintf(out, "⚙️  Optimal workers: Scanner=%d, Archiver=%d, Uploader=%d\n",
					scannerWorkers, archiverWorkers, uploaderWorkers)
			}
		}
	} else if !quiet {
		// --workers flag WAS provided, respect user's choice
		_, _ = fmt.Fprintf(out, "⚙️  Using explicit worker configuration: %d\n", workers)
	}

	// Create pipeline config. #1038: from the archive defaults every upload
	// command shares; this command left out per-file checksums and frames.
	pipelineConfig := pipeline.DefaultUploadConfig()
	pipelineConfig.ScannerWorkers = scannerWorkers
	pipelineConfig.ArchiverWorkers = archiverWorkers
	pipelineConfig.UploaderWorkers = uploaderWorkers
	pipelineConfig.S3Bucket = bucket
	pipelineConfig.S3Prefix = prefix
	pipelineConfig.S3Region = region
	pipelineConfig.S3Client = s3Client
	pipelineConfig.S3StorageClass = storageClass
	pipelineConfig.KMSKeyID = kmsKeyID // #1459: chunks, direct objects and the manifest
	// #1896: the resume state records the project, which a resume keeps. It
	// recorded none, so `cargoship resume` recorded the upload under none.
	pipelineConfig.ProjectID = projectID

	// Issue #30: AI file-type detection, if configured.
	pipelineConfig.MagikaConfig = magikaConfigFromViper()

	// Multi-prefix optimization (Phase 3)
	pipelineConfig.ShardCount = shardCount

	// Progress tracking
	progressInterval, progressCallback := createUploadProgressFor(cmd, out, progressFormat, quiet,
		term.IsTerminal(int(os.Stdout.Fd())))
	pipelineConfig.EnableProgress = progressCallback != nil
	pipelineConfig.Quiet = quiet // #1254
	pipelineConfig.ProgressInterval = progressInterval

	// Chunking
	pipelineConfig.ChunkBufferSize = 100
	pipelineConfig.ArchiveBufferSize = 100
	pipelineConfig.ResultBufferSize = 200

	// Resume capability (Issue #157)
	pipelineConfig.ResumeMode = resumeMode
	pipelineConfig.ResumeUploadID = uploadID
	pipelineConfig.EnablePartialManifest = true
	pipelineConfig.PartialManifestSaveInterval = 30 * time.Second
	pipelineConfig.SourcePath = sourceDirs[0] // Use first source dir for manifest

	// Cleanup configuration (Issue #158)
	pipelineConfig.CleanupOnFailure = cleanupOnFailure

	// #1492: a fixed chunk size; 0 leaves it adaptive. The scanner reads it
	// (ScannerConfig.ChunkTargetSizeMB), and the resume state records it. A
	// small tree would otherwise go direct, one object per file, and make no
	// chunks for the size to apply to, so a set size packs into chunks.
	// #1647: and --shards, which spreads chunks over prefixes, was dropped
	// the same way, without a word. Setting either packs into chunks, and
	// says so, as upload's chunk-only flags do (#1461).
	chunkFlags := changedFlags(cmd, "shards")
	if chunkSizeMB > 0 {
		pipelineConfig.ForceChunkSizeMB = int(chunkSizeMB)
		chunkFlags = append(chunkFlags, "--chunk-size-mb")
	}
	if len(chunkFlags) > 0 {
		pipeline.DisableAutoDirectUpload(pipelineConfig)
	}

	// Handle resume mode with auto-detect upload ID
	if resumeMode && uploadID == "" {
		// Auto-detect the most recent incomplete upload of this source (#1435)
		_, _ = fmt.Fprintln(out, "🔍 Auto-detecting most recent incomplete upload...")
		readPartial := func(ctx context.Context, id string) (*manifest.Manifest, error) {
			return manifest.DownloadPartialManifestFromS3(ctx, s3Client, bucket, prefix, id)
		}
		// #1977 review round 2 (Low 2): and the upload's local resume state,
		// as upload --resume finds it.
		local, skipped, lerr := resume.DetectInterruptedUpload(sourceDirs[0], bucket, prefix)
		// #1977 review round 3 (L2a): and of each state it couldn't read,
		// which may be the upload's (#1906).
		warnSkippedStates(cmd.ErrOrStderr(), skipped)
		if lerr != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  The local resume states couldn't be read (%v); only the partial "+
				"manifests in S3 are considered\n", lerr)
		}
		detectedID, err := autoDetectResumeUploadID(ctx, s3Client, readPartial, bucket, prefix, sourceDirs[0], local,
			cmd.ErrOrStderr())
		if err != nil {
			return fmt.Errorf("failed to auto-detect upload ID: %w", err)
		}
		pipelineConfig.ResumeUploadID = detectedID
		_, _ = fmt.Fprintf(out, "✅ Detected upload ID: %s\n", detectedID)
	}

	// #1624: resume with the KMS key the upload started with, under upload
	// --resume's rules (#1527). Without --kms-key-id the rest of the chunks
	// were stored without the key, while the manifest recorded it.
	// #1795 review round 2: the upload's local state and partial manifest are
	// read once, for its encryption and for the state it resumes with.
	var found *createResumeFound
	// The destination's versions are read with KMS, since an encrypted one may
	// hold the version's number (building the client makes no request).
	readKMS := newKMSClient(awsCfg, s3Client, bucket)
	// #2381 review: and a resume reads the other uploads' manifests with it.
	pipelineConfig.ReadKMSClient = readKMS
	// resumeKey returns the KMS key a resume of the upload, started with
	// started's encryption, takes. #1459, #1624 review round 3: it is checked
	// against security.require_encryption first, since only a new upload can
	// take a key the upload started without. It said to pass --kms-key-id or
	// set storage.kms_key_id, which the resume then refused. named is the
	// key its refusals may name as started's (resumeEncryptionNamed, #2846
	// review).
	resumeKey := func(started *resume.UploadState, named string) (string, error) {
		if err := requireStartedEncryption(settings, started, "create upload",
			"run it without --resume, with --kms-key-id or storage.kms_key_id, to start a new upload with a key"); err != nil {
			return "", err
		}
		key, _, err := resumeEncryptionNamed(started, encryptionFlags{kmsKeyID: kmsKeyID,
			keySet: cmd.Flags().Changed("kms-key-id"), configKeyID: settings.KMSKeyID},
			"or run it without --resume to start a new upload", named)
		return key, err
	}
	if resumeMode {
		if found, err = findCreateResume(ctx, cmd.ErrOrStderr(), s3Client, bucket, prefix, sourceDirs[0], pipelineConfig.ResumeUploadID); err != nil {
			return err
		}
		// #1786 review round 6: an upload that already completed is settled
		// first, as `upload --resume` settles it, before the checks that hold
		// a resume to the upload's settings. Once its directory changed, the
		// run is a new upload, which takes the run's own flags: a --kms-key-id
		// the upload was stored without exited 2 here. While it is unchanged,
		// there is nothing to do, under the encryption it was stored with.
		//
		// Round 7 (I3): with no local state of it on this machine (it ran on
		// another host, or `resume clean` removed it), the final manifest is
		// looked for here too. The pipeline found it, so a changed directory
		// was an error that said to run the command again, and every run said
		// the same. It is a new upload now, as with a state. findCreateResume
		// finds it (#2004).
		if done := found.done; done != nil {
			store := syncManifestStore{s3: s3Client, kms: readKMS, bucket: bucket, prefix: prefix}
			local := found.local
			nothing, serr := settleCompleted(ctx, out, cmd.ErrOrStderr(), store, done, local, sourceDirs[0], completedHolds{
				// #1934: as this run records an upload, when nothing did.
				// #2992: bounded (recordCompletedBounded).
				record: recordCompletedBounded(ctx, cmd.ErrOrStderr(), done, completedCost{projectID: projectID,
					storageClass: storageClass, region: region, location: cost.UploadLocation(bucket, prefix)}),
				unchanged: func(stored *manifest.Manifest) error {
					return createCompletedKept(ctx, found, done, stored, resumeKey, storageClass,
						cmd.Flags().Changed("storage-class"), projectID, cmd.Flags().Changed("project"), s3Client, bucket, prefix)
				},
				// Round 7 (I2): the new upload keeps the encryption the
				// completed one was stored with, unless this run names its own.
				superseding: func(stored *manifest.Manifest) error {
					was := storedEncryption(done, prefix, stored, local)
					return supersedeEncryption(was, startedKey(was, local), encryptionFlags{
						kmsKeyID: kmsKeyID, keySet: cmd.Flags().Changed("kms-key-id"), configKeyID: settings.KMSKeyID,
					}, resumeByCreate, sourceDirs[0], false)
				},
			})
			if serr != nil {
				return serr
			}
			if nothing {
				// --resume takes one directory (createPipelinePreRunE).
				return printCompletedJSON(results, progressFormat, sourceDirs[0], done)
			}
			// A new upload, as with no state: not the superseded state's
			// resume, so none of its settings, nor its checks just before
			// the manifest is written. Applying them recorded the old
			// change set as a second version on the same parent, a fork,
			// and stored nothing new. A key it has was checked above.
			resumeMode, found = false, nil
			pipelineConfig.ResumeMode, pipelineConfig.ResumeUploadID = false, ""
			if err := requireEncryption(settings, kmsKeyID, "create upload"); err != nil {
				return err
			}
			if err := refuseOldDefaultClass(settings, "upload", storageClass); err != nil { // #2318 review round 4: a new upload's class
				return err
			}
			// Round 7b (c): the completed upload stays changed since, so a
			// later run that names it starts another new upload, every time.
			// The new upload's ID is chosen here, so it can be named first.
			newID, err := manifest.NewUploadID(time.Now())
			if err != nil {
				return err
			}
			pipelineConfig.UploadID = newID
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  --resume: upload %s is complete, and %s changed since it, so this "+
				"run starts new upload %s. A later run with --upload-id %s starts another new upload, every time: "+
				"run it with --upload-id %s instead.\n", done.UploadID, sourceDirs[0], newID, done.UploadID, newID)
		}
	}
	var keptTags map[string]string // #1957 review round 4: the --tag values the resume records, resumeTags'
	if resumeMode {
		started, partialOnly, err := found.encryption(ctx, s3Client, bucket, prefix)
		if err != nil {
			return err
		}
		// #2403 review round 2: the upload's objects are listed for its mode,
		// its class and its key, once (uploadListing). Round 4: keeping no
		// more than a first page, and what the class and key checks need.
		listing := &uploadListing{storedKeyAPI: s3Client}
		keySet := cmd.Flags().Changed("kms-key-id")
		if started != nil {
			// #1798 review round 2: a resume keeps the transfer mode the upload
			// started in (#1282), so on one that stores each file as its own
			// object these flags can't apply. It said it packed every file into
			// chunks, and resumed direct. Upload refuses them so (#1461).
			if len(chunkFlags) > 0 && found.transferMode() == resume.TransferModeDirect {
				return directChunkFlagsError(started.UploadID, chunkFlags)
			}
			if started.EncryptManifest {
				// #1624 review: found by its encrypted partial manifest alone
				// (no local state), it is resumed where it was started.
				where := ""
				if partialOnly {
					where = " on the host that started it, which holds its resume state"
				}
				return fmt.Errorf("%w: upload %s was started with --encrypt-manifest, which create upload doesn't take; "+
					"resume it with `cargoship resume %s`%s", ErrUsage, started.UploadID, shellArg(started.UploadID), where)
			}
			// #2022: nothing records the mode, as when the upload's local
			// state, saved by v0.46.0 or earlier, records none and it was
			// interrupted before its first partial-manifest save. The objects
			// say, as with no local state (below).
			if found.transferMode() == "" {
				if err := keepListedResumeMode(ctx, listing, bucket, prefix, found.id, chunkFlags, pipelineConfig); err != nil {
					return err
				}
			}
			// #1459, #1624 review round 3: against the key the resume takes,
			// first, since only a new upload can take a key the upload started
			// without. It said to pass --kms-key-id or set storage.kms_key_id,
			// which the resume then refused.
			if err := requireStartedEncryption(settings, started, "create upload",
				"run it without --resume, with --kms-key-id or storage.kms_key_id, to start a new upload with a key"); err != nil {
				return err
			}
			// #1887: with the key, what upload --resume keeps (keptOnResume),
			// from the upload's local state: the storage class, which was
			// --storage-class's, STANDARD by default, so the rest of a GLACIER
			// upload was stored in STANDARD and priced there, and the shard
			// count. Its tiers and transfer mode are the state's settings,
			// applied below (ApplyUploadSettings). #1896: and the project.
			from, kerr := found.keptFrom(ctx, listing, bucket, prefix, started, storageClass,
				cmd.Flags().Changed("storage-class"), cmd.ErrOrStderr())
			if kerr != nil {
				return kerr
			}
			kept, kerr := keptOnResume(from, createResumeAsked(cmd, found.local,
				encryptionFlags{kmsKeyID: kmsKeyID, keySet: keySet, configKeyID: settings.KMSKeyID},
				storageClass))
			if kerr != nil {
				return kerr
			}
			kmsKeyID, storageClass, projectID, keptTags = kept.kmsKeyID, kept.storageClass, kept.project, kept.tags
			if err := refuseOldDefaultClass(settings, "upload", storageClass); err != nil { // #2318 review round 3, as above
				return err
			}
			// #2403 review round 2, item 1: with no local state here, a
			// partial manifest that records no key may be one stored in place
			// of an --encrypt-manifest upload's encrypted one. Only the objects
			// the upload stored show its key then. Round 3: so may one that
			// records a key, which the run took, and stored the rest under.
			if found.local == nil {
				if err := found.refuseKeyOnlyTheObjectsShow(ctx, listing, readKMS, bucket, prefix, kmsKeyID, keySet,
					cmd.ErrOrStderr()); err != nil {
					return err
				}
			}
			pipelineConfig.KMSKeyID, pipelineConfig.S3StorageClass = kmsKeyID, storageClass
			if kept.shardCount > 0 {
				pipelineConfig.ShardCount = kept.shardCount
			}
			// #1968: and the chunk size, which ApplyUploadSettings doesn't
			// apply: it is outside the state's settings.
			pipelineConfig.ForceChunkSizeMB = kept.chunkSizeMB
			found.warnChunkSizeUnrecorded(cmd.ErrOrStderr(), cmd.Flags().Changed("chunk-size-mb"))
		} else {
			// #1856: nothing records how the upload stores its files, as when
			// it was interrupted before its first partial-manifest save and its
			// local state isn't on this host. The objects it stored say, and
			// the pipeline keeps the mode they show, so a direct one is
			// refused the flags as above. It said it packed every file into
			// chunks, and resumed direct. #1856 review round 1: the upload is
			// listed once, here, and the pipeline keeps what this listing
			// found (KeepListedTransferMode). A listing that fails refuses the
			// flags, since nothing then says how the upload stores its files.
			// Without the flags, the pipeline lists it, as it always has.
			if err := keepListedResumeMode(ctx, listing, bucket, prefix, found.id, chunkFlags, pipelineConfig); err != nil {
				return err
			}
			// #1459: nothing to resume was found, so it runs as a new upload,
			// with its own key. #2318 review round 4: and its own class.
			if err := requireEncryption(settings, kmsKeyID, "create upload"); err != nil {
				return err
			}
			if err := refuseOldDefaultClass(settings, "upload", storageClass); err != nil {
				return err
			}
			// #2403 review round 2, item 1: under the upload's ID, over the
			// objects it stored, as an --encrypt-manifest upload whose
			// encrypted partial manifest was deleted, or a run interrupted
			// before its first partial-manifest save, left them. Only they
			// show its key.
			if err := found.refuseKeyOnlyTheObjectsShow(ctx, listing, readKMS, bucket, prefix, kmsKeyID, keySet,
				cmd.ErrOrStderr()); err != nil {
				return err
			}
		}
	}

	// #1740: a resume makes the checks `cargoship resume` makes (resumeGuards),
	// and resumes the upload with the settings it was started with, as that
	// does. Resuming an interrupted `upload --incremental`, create upload made
	// none: it recorded the version on a parent that was gone, or with a
	// number another version held, and stored the whole tree, since it set no
	// change set. The checks run again just before the manifest is written.
	var resumed *resume.UploadState
	role := parentRole{}
	// #2100 review: the resume's warning that its state's frame size is below
	// the minimum, said once its pipeline is set up, so a resume refused
	// before then (replanResume, the budget gate) doesn't say how it frames.
	var frameWarn bytes.Buffer
	if resumeMode {
		id := pipelineConfig.ResumeUploadID
		if resumed, err = found.state(); err != nil {
			return err
		}
		if resumed != nil {
			role = parentRole{resumed: id, cycle: cycleOf(resumed), again: "run the same command again"}
			parent, numbered, judged, err := resumeGuards(ctx, cmd.ErrOrStderr(), s3Client, readKMS,
				resumed, role, incrementalWay{resumed: id, by: resumeByCreate}, prevFile{})
			var done *pipeline.CompletedUploadError
			switch {
			case errors.As(err, &done):
				// #1786 review round 6: the upload completed after the check
				// above, which resumeGuards makes again first, as another run
				// of it can complete it. The run is set up as the resume, so a
				// directory changed since is an error that says to run the
				// command again (completedSinceCheck), as for `upload --resume`.
				store := syncManifestStore{s3: s3Client, kms: readKMS, bucket: bucket, prefix: prefix}
				if serr := completedSinceCheck(ctx, out, cmd.ErrOrStderr(), store, done, resumed, sourceDirs[0]); serr != nil {
					return serr
				}
				// --resume takes one directory (createPipelinePreRunE).
				return printCompletedJSON(results, progressFormat, sourceDirs[0], done)
			case err != nil:
				return err
			default:
				pipeline.ApplyUploadSettings(pipelineConfig, resumed.Settings, &frameWarn)
				// #1957 review round 3: the project the resume kept, the state's
				// or, for a state that records none, --project's. It gates and
				// records the upload, and ApplyUploadSettings put the state's,
				// "", back, so the re-saved state recorded none, and the next
				// resume took its own --project, or none.
				pipelineConfig.ProjectID = projectID
				// Round 4 (Low 5): and its tags, resumeTags': the state's while it
				// records a project, and else the run's, which create upload
				// takes none of. ApplyUploadSettings put the state's back, so a
				// state that records tags and no project labelled Q's record
				// with them.
				pipelineConfig.Tags = keptTags
				pipeline.KeepRecordedAccesses(pipelineConfig.TierSelector, resumed) // #1825, #1835 review round 4
				pipelineConfig.S3Client = incrementalGuard(parent, s3Client, role, numbered)
				// #1959 review round 1 (F1): what the source holds now, as
				// `cargoship resume` stores it.
				// #2620 review: with the trust resumeGuards judged with, none,
				// since create upload --resume takes no trust flag.
				if err := replanResume(ctx, cmd.ErrOrStderr(), s3Client, readKMS, resumed, pipelineConfig, sourceDirs[0],
					incrementalWay{resumed: id, by: resumeByCreate}, judged, prevFile{}); err != nil {
					return err
				}
			}
		}
	}
	if len(chunkFlags) > 0 && !quiet {
		_, _ = fmt.Fprint(out, chunkFlagsNotice(chunkFlags))
	}

	// #1249: the caps, for every directory's upload together. #1294: each is
	// priced on its own, as one object per file when the pipeline will store
	// that directory's files directly. #1887: a resume of an --auto-tier
	// upload is tiered by its state's selector, so it is priced at the dearest
	// class that reaches, as upload's is (#1443); it was priced at
	// --storage-class's.
	// #2880: the gate's reservations, if it made them: one for each
	// directory's upload (#2880 review), checked together. Each is released
	// once its record counts what its run stored, or the run stored nothing,
	// and left for the resume of a run that stopped with data stored
	// (endBudgetHold).
	var budgetHolds []*cost.BudgetHold
	if costMgr != nil {
		loads := make([]budgetLoad, 0, len(sourceDirs))
		for _, dir := range sourceDirs {
			dirConfig := *pipelineConfig
			dirConfig.SourcePath = dir
			// #2609: the files the pipeline stores, a resumed incremental's
			// change set (IncludeOnlyFiles) and none an exclusion it resumes
			// with matches, as `cargoship resume`'s gate scans them (#2097).
			files, sErr := gateScan(dir, &dirConfig)
			if sErr != nil {
				return gateScanError("upload", dir, sErr) // #1682
			}
			var dirBytes int64
			for _, f := range files {
				dirBytes += f.Size
			}
			load := budgetLoad{sizeGB: float64(dirBytes) / (1024 * 1024 * 1024),
				objects: gateObjects(ctx, &dirConfig, dir, len(files)), classes: autoTierClasses(pipelineConfig.TierSelector)}
			load.small = smallFiles(load.objects, files)                     // #2198
			load.members = gateMembers(load.objects, &dirConfig, dir, files) // #1970
			// #2199: a resume's record books what the interrupted runs stored
			// from when the first started, so the gate does. --resume takes
			// one directory. #2880 review: and it names its upload, with or
			// without a local state, so the gate replaces the reservation its
			// stopped run left rather than counting it too.
			load.uploadID = pipelineConfig.ResumeUploadID
			load.location = cost.UploadLocation(bucket, prefix) // #3018
			loads = append(loads, resumedLoad(load, found.gateState(resumed)))
		}
		holds, err := enforceBudgetCapsEach(ctx, cmd.ErrOrStderr(), costMgr, projectID, cargoconfig.StorageClass(storageClass), region, loads...)
		if err != nil {
			return err
		}
		budgetHolds = holds
		for _, hold := range holds {
			defer endBudgetHold(cmd.ErrOrStderr(), hold)
		}
	}

	// #1017: one pipeline, and so one upload with its own upload ID and manifest,
	// per source directory, run one after another; the first failure stops the
	// run. A Pipeline is single-use (its channels close when a run ends) and its
	// SourcePath confines reads to one tree, so running one pipeline for a second
	// directory panicked with "close of closed channel".
	//
	// #1898: SIGINT or SIGTERM stops the run as it stops upload's (#1244):
	// it keeps what it stored, saves the partial manifest and the resume
	// state, and exits 130 or 143. It ran on a context nothing cancelled,
	// so a signal killed it mid-run and saved nothing. #1977 review round 2
	// (Low 1): one handler for the whole run, so a signal between two
	// directories' uploads, or as one completes, stops the run before the
	// next. A handler for each pipeline run caught one that landed as its
	// upload completed, and the run uploaded the rest and exited 0; one
	// between them had none.
	runCtx, caughtSignal, stopSignals := signalHandler(ctx)
	boundBudgetHolds(runCtx, budgetHolds...) // #2991: each directory's end, after a signal
	// lastID is the upload of the last directory the run finished, and warned
	// whether a signal was said to arrive after it (#1977 review round 3).
	// running is the upload the run was at, as a warning names it.
	// #3155 review, round 3: dirs holds each directory's pipeline, which
	// holds the lock of its upload's runs (#3137) past its refused version's
	// delete (refusedRun), until the next directory's is made, and the last
	// until this returns.
	lastID, warned, running, dirs := "", false, "create upload", dirPipelines{}
	var leftOut []error // #1766: the uploads that left files out
	defer func() {
		dirs.close()
		stopSignals()
		// #2038 review, Low 2: a signal delivered as a directory's upload
		// failed on its own, after the check below, is caught by this stop.
		// It was never read, so the failure said nothing of it. It is said,
		// as upload says it, and the failure is the run's own.
		if sig := caughtSignal(); sig != nil && !warned && retErr != nil && !errors.As(retErr, new(*InterruptedError)) {
			warnSignalOnFailure(cmd.ErrOrStderr(), sig, running)
		}
	}()
	for i, sourceDir := range sourceDirs {
		// #2880 review: this directory's reservation, nil for none.
		var budgetHold *cost.BudgetHold
		if i < len(budgetHolds) {
			budgetHold = budgetHolds[i]
		}
		// #2038 review round 2: the previous directory's upload completed, so
		// a failure before this one's run names neither.
		running = "create upload"
		dirConfig := *pipelineConfig
		dirConfig.SourcePath = sourceDir // replaces the first directory's, set above
		dirConfig.SourceLink = sourceLinks[i]
		pipe, err := dirs.next(&dirConfig)
		if done := (*pipeline.CompletedUploadError)(nil); errors.As(err, &done) {
			// #1786 review round 4: the upload completed after resumeGuards'
			// check, as another run of it can complete it. The run is set up
			// as the resume, so a directory changed since is an error that
			// says to run the command again (completedSinceCheck), as for
			// `upload --resume`. Round 3 started a new upload here, with the
			// resume's settings and checks.
			// #2880 review, round 5: by the run that completed it, which
			// records it, so nothing is left to resume.
			completedBudgetHold(cmd.ErrOrStderr(), budgetHold, ledgerRecords(cmd.ErrOrStderr(), costMgr, done.UploadID),
				cost.UploadLocation(bucket, prefix))
			var state *resume.UploadState
			if st, lerr := resume.LoadState(done.UploadID); lerr == nil {
				state = st // for its exclude patterns
			}
			store := syncManifestStore{s3: s3Client, kms: newKMSClient(awsCfg, s3Client, bucket), bucket: bucket, prefix: prefix}
			if serr := completedSinceCheck(ctx, out, cmd.ErrOrStderr(), store, done, state, sourceDir); serr != nil {
				return serr
			}
			if err := printCompletedJSON(results, progressFormat, sourceDir, done); err != nil {
				return err
			}
			lastID = done.UploadID
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to create pipeline for %s: %w", sourceDir, err)
		}
		_, _ = frameWarn.WriteTo(cmd.ErrOrStderr()) // --resume takes one directory
		pipe.SetProgressCallback(progressCallback)  // nil when there is no progress to report

		if sig := caughtSignal(); sig != nil {
			return notStartedDir(sig, args, i, dirConfig.ResumeUploadID, pipe)
		}
		running = "upload " + dirConfig.UploadID
		nameBudgetHold(cmd.ErrOrStderr(), budgetHold, dirConfig.UploadID) // #2880 review
		result, err := pipe.Run(runCtx, sourceDir)
		ranBudgetHold(cmd.ErrOrStderr(), budgetHold, result, cost.UploadLocation(bucket, prefix)) // #2880 review: by what the run stored
		sig := caughtSignal()
		if interruptedRun(sig, result, err) {
			// #2392: saved, or stopped before it saved one. #3182: or as it
			// wrote its final manifest, which S3 may yet store.
			return interruptedDir(uploadInterrupted(sig, dirConfig.UploadID, result, args[i]), args, i)
		}
		if sig != nil {
			// The run had already completed, and the upload stands; or it
			// failed on its own, and that failure is reported (#2038 review).
			warnRunSignal(cmd.ErrOrStderr(), sig, dirConfig.UploadID, result, err)
			warned = true
		}
		if err != nil {
			return fmt.Errorf("pipeline failed for %s: %w", sourceDir, err)
		}

		if !result.Success {
			// #1740: a check just before the manifest was written refused the
			// version, as for any resume.
			// #2050 review round 1: a cycle's leftovers are recorded as the
			// upload is below, by a manager of the record's own (#2992).
			if refused := refusedRun(ctx, s3Client, bucket, prefix, result.UploadID, result.Errors, role, resumed,
				heldRecorder(ctx, cmd.ErrOrStderr(), nil, completedCost{projectID: projectID, storageClass: storageClass,
					region: region, uploadID: result.UploadID, location: cost.UploadLocation(bucket, prefix),
					tags: pipelineConfig.Tags, resumed: found.resumedRun(resumed, result), hold: budgetHold, started: result.Started}), budgetHold); refused != nil { // #2199, #3011
				return refused
			}
			// #1622: the final manifest may be stored. Nothing was deleted, and
			// --resume finishes the upload either way.
			if u := unconfirmedManifest(result); u != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "\n⚠️  Upload %s of %s: the final manifest is unconfirmed\n", result.UploadID, sourceDir)
				return fmt.Errorf("%w. Run the same command with --resume: it writes the manifest if it isn't stored, "+
					"and if it is, says the upload already completed, which it then is", u)
			}
			// Issue #103 Phase 2: Display detailed per-shard error breakdown with classification
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "\n❌ Upload failed for %s\n\n", sourceDir)

			// Create error classifier
			classifier := pipeline.NewErrorClassifier()

			// Group failed jobs by shard and collect error types
			shardErrors := make(map[int][]*pipeline.Job)
			errorTypeCount := make(map[pipeline.ErrorType]int)
			var firstClassifiedError *pipeline.ClassifiedError
			// #1464: the upload's own shards; this listed 0-7 whatever it had.
			// NewPipeline filled in the default when --shards was 0.
			shards := dirConfig.ShardCount

			for _, job := range result.FailedJobs {
				shardErrors[job.ShardID] = append(shardErrors[job.ShardID], job)
				shards = max(shards, job.ShardID+1)

				// Classify the first error we encounter for summary
				if firstClassifiedError == nil && job.Error != nil {
					firstClassifiedError = classifier.Classify(job.Error)
				}

				// Count error types
				if job.Error != nil {
					classified := classifier.Classify(job.Error)
					errorTypeCount[classified.Type]++
				}
			}

			// Display per-shard status
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Shard Status:\n")
			for shardID := 0; shardID < shards; shardID++ {
				jobs := shardErrors[shardID]
				if len(jobs) == 0 {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "  Shard %d (shard-%d): ✅ Success\n", shardID, shardID)
				} else {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "  Shard %d (shard-%d): ❌ Failed (%d jobs)\n", shardID, shardID, len(jobs))
					for _, job := range jobs {
						if job.AttemptNumber > 1 {
							_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "    • Job %d: Failed after %d attempts\n", job.ID, job.AttemptNumber)
						} else {
							_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "    • Job %d: Failed on first attempt\n", job.ID)
						}

						// Classify and display error with type
						if job.Error != nil {
							classified := classifier.Classify(job.Error)
							_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "      Type: %s\n", classified.Type)
							_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "      %s\n", classified.UserMessage)
						}
					}
				}
			}

			// Display error summary with most common error type
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "\n📊 Error Summary:\n")
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "   Total errors: %d\n", len(result.Errors))

			// Show error type breakdown
			if len(errorTypeCount) > 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "   Error types:\n")
				for errType, count := range errorTypeCount {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "     • %s: %d\n", errType, count)
				}
			}

			// Display troubleshooting tips for the most common error type
			if firstClassifiedError != nil && len(firstClassifiedError.TroubleshootingTips) > 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "\n💡 Troubleshooting Tips:\n")
				for _, tip := range firstClassifiedError.TroubleshootingTips {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "   • %s\n", tip)
				}
			}

			// #1359: and what the cleanup left in S3.
			if cerr := result.CleanupError(); cerr != nil {
				return fmt.Errorf("pipeline completed with %d errors; %w", len(result.Errors), cerr)
			}
			return fmt.Errorf("pipeline completed with %d errors", len(result.Errors))
		}

		// #1249: record what this upload stored, so its project's quota and the
		// global ceiling fill, under the rule upload and sync follow: with
		// --project, or into an existing budget store. Best-effort: the bytes
		// are already in S3. #1438: a resume records the whole upload, not
		// only what it sent. #1887: per class, as upload records it (#1497):
		// a resume of an --auto-tier upload is tiered. It recorded the whole
		// upload in --storage-class's class.
		uploadedBytes, uploadedStored := result.TotalBytes, result.StoredBytes() // #1702
		if resumeMode {
			uploadedBytes = resumeRecordedBytes(pipe.GetManifest(), result, uploadedBytes)
			uploadedStored = resumeRecordedStored(pipe.GetManifest(), result, uploadedStored)
		}
		// #2043 review M1: with the early deletion of what a resume's sweep
		// deleted (recordResumeCost).
		//
		// #2992: by a manager the record loads itself, under costRecordBound
		// (costRecordContexts), as upload's record is made. It was made by
		// the gate's, whose s3:// store keeps the command's context, which
		// nothing times out, so a store that took the record's save and never
		// answered held the run after its upload, with no word, until it was
		// killed. Not by the gate's under a bound, as sync's is (gateContext):
		// that manager records each directory's upload in turn, so a bound
		// from the first directory's record on would end its store for the
		// record of every later directory that ran past it.
		recordResumeCost(ctx, cmd.ErrOrStderr(), nil, completedCost{
			projectID: projectID, storageClass: storageClass, region: region,
			uploadID: result.UploadID, bytes: uploadedBytes, stored: uploadedStored, objects: result.StoredObjects(),
			usage:    uploadClassUsage(storageClass, result, uploadedBytes, uploadedStored),
			location: cost.UploadLocation(bucket, prefix),
			// #1896: with the upload's --tag values, as `cargoship resume`
			// records them: the state's, which a resume applies; none for a new
			// upload, which create upload takes none for.
			tags: pipelineConfig.Tags,
			// #2199: what the interrupted runs stored, booked from when the
			// first one started.
			resumed:   found.resumedRun(resumed, result),
			hold:      budgetHold, // #2880 review
			completed: true,
			started:   result.Started, // #3011
		}, result)
		// #2880 review: this directory's reservation goes now, once its
		// record counts it, rather than counting it beside the record until
		// the last directory's run returns.
		endBudgetHold(cmd.ErrOrStderr(), budgetHold)

		// Print newline after progress display (if TUI mode was active)
		if !quiet && progressFormat == "tui" && term.IsTerminal(int(os.Stdout.Fd())) {
			_, _ = fmt.Fprintln(cmd.OutOrStdout())
		}

		// Print summary
		if !quiet {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\n✅ Upload complete: %s\n", sourceDir)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "   Upload ID:  %s\n", result.UploadID)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "   Files:      %d\n", result.TotalFiles)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "   Size:       %.2f GB\n", float64(result.TotalBytes)/(1024*1024*1024))
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "   Duration:   %v\n", result.TotalTime)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "   Throughput: %.2f MB/s\n", float64(result.TotalBytes)/(1024*1024)/result.TotalTime.Seconds())
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "   S3 Location: s3://%s/%s\n", bucket, prefix)
			printLegacyKept(cmd.OutOrStdout(), result.LegacyKept) // #2312
		}

		// JSON output mode: one line per directory, naming its upload (#1017).
		if progressFormat == "json" {
			if err := printCreateUploadJSON(results, createUploadJSON{
				Status: "success", Source: sourceDir, UploadID: result.UploadID,
				Files: result.TotalFiles, Bytes: result.TotalBytes,
				DurationSeconds: math.Round(result.TotalTime.Seconds()*100) / 100,
				SkippedFiles:    result.SkippedFiles, // #1766
				// #2312: the copies a direct upload before v0.44.0 left.
				LegacyKept: legacyKeptOf(result.LegacyKept),
			}); err != nil {
				return err
			}
		}
		// #1766: a directory whose upload left files out is recorded, as the
		// rest are; the command exits 1 once each is uploaded.
		if left := leftOutError(cmd.ErrOrStderr(), result); left != nil {
			leftOut = append(leftOut, left)
		}
		lastID = result.UploadID
	}
	// #1977 review round 3: and one after the last directory's run, as it
	// recorded the cost and printed the result, which the check before the
	// next directory's run never saw. It was taken in silence, exit 0.
	// #2038: the handler is stopped first, so one that arrives after the
	// check isn't caught unsaid, and one delivered as it stops is caught.
	stopSignals()
	if sig := caughtSignal(); sig != nil && !warned {
		warnLateSignal(cmd.ErrOrStderr(), sig, lastID)
	}

	return errors.Join(leftOut...)
}

// warnLateSignal warns on w that sig arrived once upload id was complete,
// which it stands (#1898).
func warnLateSignal(w io.Writer, sig os.Signal, id string) {
	_, _ = fmt.Fprintf(w, "⚠️  %s arrived after upload %s completed; the upload is complete\n", signalName(sig), id)
}

// interruptedDir is the error for a run of args[i], one of create upload's
// SOURCE_DIRs, that a signal stopped (#1898).
func interruptedDir(stopped *InterruptedError, args []string, i int) error {
	if len(args) == 1 {
		return stopped
	}
	return &createInterruptedError{InterruptedError: stopped, dir: args[i], done: args[:i], left: args[i+1:]}
}

// notStartedDir is the error for a run of create upload's SOURCE_DIRs that a
// signal stopped before args[i]'s upload started (#1977 review round 2): it
// stopped no upload, so it names none to resume. resumeID is the upload a
// `--resume` run was to continue, "" for a new upload: round 3 (F1), that
// upload is as it was, so the error is the one a stop of its run gives, which
// says to run the command again with --resume and names it, in a --json
// error too. It said to upload the directory without --resume, which starts
// another upload and leaves that one's stored chunks behind. It closes pipe,
// the run's pipeline, which holds its upload's lock (#3137); pipe may be nil.
func notStartedDir(sig os.Signal, args []string, i int, resumeID string, pipe *pipeline.Pipeline) error {
	_ = pipe.Close() // #3137: the lock of its upload's runs, which it took
	if resumeID != "" {
		return interruptedDir(&InterruptedError{Signal: sig, UploadID: resumeID}, args, i)
	}
	return &createInterruptedError{InterruptedError: &InterruptedError{Signal: sig}, done: args[:i], left: args[i:]}
}

// createInterruptedError is a create upload of several directories that
// SIGINT or SIGTERM stopped (#1898). Each directory is its own upload, and
// --resume takes one SOURCE_DIR, so "run the same command with --resume" is
// refused: it names the directory to resume alone, and the directories the
// run completed and didn't start. It unwraps to the *InterruptedError, so it
// exits 130 or 143.
type createInterruptedError struct {
	*InterruptedError
	dir        string   // the SOURCE_DIR whose upload was stopped, "" when it stopped none (notStartedDir)
	done, left []string // the SOURCE_DIRs uploaded before it, and not started
}

// Error names the signal, the command that continues the stopped upload, and
// the other directories.
func (e *createInterruptedError) Error() string {
	msg := fmt.Sprintf("upload %s of %s interrupted by %s: the chunks stored so far and the resume state are kept; "+
		"run the same command with --resume and %s as its only SOURCE_DIR to continue it",
		e.UploadID, e.dir, signalName(e.Signal), e.dir)
	switch {
	case e.dir != "" && e.Manifest != "": // #3182
		msg = e.manifestMayLand()
	case e.dir != "" && e.Unsaved && !e.Started: // #2392
		msg = fmt.Sprintf("upload %s of %s interrupted by %s before it stored anything: nothing is kept and no "+
			"resume state was saved, so uploading %s again is all it takes", e.UploadID, e.dir, signalName(e.Signal), e.dir)
	case e.dir != "" && e.Unsaved && e.Partial: // #2392 review: create upload --resume finds it
		msg = fmt.Sprintf("upload %s of %s interrupted by %s: the chunks stored so far and its partial manifest are "+
			"kept, but its local resume state isn't; run the same command with --resume and %s as its only SOURCE_DIR "+
			"to continue it, which finds the upload by its partial manifest", e.UploadID, e.dir, signalName(e.Signal), e.dir)
	case e.dir != "" && e.Unsaved:
		msg = fmt.Sprintf("upload %s of %s interrupted by %s: what it stored so far is kept, but no resume state was "+
			"saved, so --resume can't continue it. Uploading %s again uploads it as a new upload, and "+
			"`cargoship delete` upload %s removes what this one stored", e.UploadID, e.dir, signalName(e.Signal), e.dir,
			e.UploadID)
	}
	if e.dir == "" {
		msg = fmt.Sprintf("create upload interrupted by %s before the upload of %s started; it stopped no upload",
			signalName(e.Signal), e.left[0])
	}
	if len(e.done) > 0 {
		msg += ". Completed: " + strings.Join(e.done, ", ")
	}
	if len(e.left) > 0 {
		msg += ". Not started (upload without --resume): " + strings.Join(e.left, ", ")
	}
	return msg
}

// manifestMayLand is Error's first sentence for a directory whose upload the
// signal stopped as it wrote its final manifest, which S3 may yet store at
// e.Manifest (#3182). It names --resume with the directory, which continues
// the upload from its local resume state or its partial manifest, and never
// a delete of what the manifest names.
func (e *createInterruptedError) manifestMayLand() string {
	head := fmt.Sprintf("upload %s of %s interrupted by %s as it wrote its final manifest, which S3 may yet store at %s. "+
		"Nothing was deleted", e.UploadID, e.dir, signalName(e.Signal), e.Manifest)
	if e.Unsaved && !e.Partial {
		return fmt.Sprintf("%s: what it stored so far is kept, but no resume state was saved, so --resume can't "+
			"continue it. %s", head, mayLandSettled(e.UploadID, e.Manifest, "uploading "+e.dir+" again"))
	}
	return fmt.Sprintf("%s: what it stored so far is kept; run the same command with --resume and %s as its only "+
		"SOURCE_DIR: %s", head, e.dir, resumeFinishes)
}

// Unwrap returns the *InterruptedError, whose exit code is 130 for SIGINT and
// 143 for SIGTERM.
func (e *createInterruptedError) Unwrap() error { return e.InterruptedError }

// createCompletedKept holds a `create upload --resume` of found's upload, which
// a resume found completed (done) with its directory unchanged since, to what
// the upload was stored with, as completedKept holds `upload --resume` (#1786
// review rounds 6 and 7). resumeKey checks the encryption: what found records,
// or, with no local state of the upload on this machine, what its final
// manifest, stored, records. Round 7 (I1): and the storage class, as a resume
// of the upload checks it (resumeStorageClassOr), storageClass being the run's
// and classSet whether --storage-class was passed. A different --storage-class
// exited 0, saying there was nothing to resume, where `upload --resume` exits
// 2. create upload takes no --auto-tier, and keeps a tiered upload's tiers.
// Without a local state the class can't be checked, since the final manifest
// doesn't record it, so a --storage-class is refused: it would be taken, and
// not known to be the upload's. #1896: and the project the local state
// records (resumeProject), project being --project and projectSet whether it
// was passed. With no local state no project is recorded, so --project's is
// taken. #2846 review: the key a refusal names is the one this machine's
// resume state records too (startedKey); with none, what the final manifest
// records is named no more than a sync names it (#2844).
func createCompletedKept(ctx context.Context, found *createResumeFound, done *pipeline.CompletedUploadError,
	stored *manifest.Manifest, resumeKey func(*resume.UploadState, string) (string, error), storageClass string, classSet bool,
	project string, projectSet bool, client *s3.Client, bucket, prefix string) error {
	started := storedEncryption(done, prefix, stored, nil)
	if found.local != nil {
		var err error
		if started, _, err = found.encryption(ctx, client, bucket, prefix); err != nil {
			return err
		}
	}
	if _, err := resumeKey(started, startedKey(started, found.local)); err != nil {
		return err
	}
	if found.local == nil {
		if classSet {
			return fmt.Errorf("%w: upload %s already completed, and its storage class can't be checked against "+
				"--storage-class %s: this machine has no local resume state of it, which records the class, and its "+
				"manifest doesn't. Run it without --storage-class", ErrUsage, done.UploadID, storageClass)
		}
		return nil
	}
	const restart = "or run it without --resume to start a new upload"
	tiered := found.local.Settings != nil && found.local.Settings.Tier != nil
	if _, err := resumeStorageClassOr(found.local, storageClass, classSet, tiered, restart); err != nil {
		return err
	}
	_, err := resumeProject(found.local, project, projectSet, restart)
	return err
}

// printCompletedJSON prints, with --progress-format json, the line of
// sourceDir, whose resumed upload, done, had already completed with nothing
// to upload: as `upload --json` says it (#1786 review round 3, N2, #1017).
func printCompletedJSON(w io.Writer, progressFormat, sourceDir string, done *pipeline.CompletedUploadError) error {
	if progressFormat != "json" {
		return nil
	}
	return printCreateUploadJSON(w, createUploadJSON{Status: "success", Source: sourceDir,
		UploadID: done.UploadID, AlreadyCompleted: true, ManifestKey: done.Key})
}

// printCreateUploadJSON prints res, one directory's line, on w.
func printCreateUploadJSON(w io.Writer, res createUploadJSON) error {
	line, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("encode the result for %s: %w", res.Source, err)
	}
	_, _ = fmt.Fprintln(w, string(line))
	return nil
}

// createUploadJSON is the line `create upload --progress-format json` prints
// for each directory it uploaded. A directory whose resumed upload had
// already completed, with nothing to upload, gets its upload's line with
// already_completed and manifest_key set, and no counts, as `upload --json`
// says it (#1786 review round 3).
type createUploadJSON struct {
	Status           string  `json:"status"`
	Source           string  `json:"source"`
	UploadID         string  `json:"upload_id"`
	AlreadyCompleted bool    `json:"already_completed,omitempty"`
	ManifestKey      string  `json:"manifest_key,omitempty"`
	Files            int64   `json:"files"`
	Bytes            int64   `json:"bytes"`
	DurationSeconds  float64 `json:"duration_seconds"`
	// SkippedFiles are the files the directory's upload left out because
	// they vanished, were replaced, or changed while they were read (#1766):
	// its manifest records the rest, and the command exits 1.
	SkippedFiles []pipeline.SkippedFile `json:"skipped_files,omitempty"`
	// LegacyKept is what a resume kept at keys a direct upload before
	// v0.44.0 stored its files at, which no manifest names (#2312).
	LegacyKept *legacyKeptJSON `json:"legacy_kept,omitempty"`
}

// createUploadProgress returns the TUI progress callback for one directory's
// pipeline.
func createUploadProgress(cmd *cobra.Command) func(pipeline.Progress) {
	return func(p pipeline.Progress) {
		// Clear line and move cursor to start
		// #2815: the CLI's own control sequence, written as it is.
		_, _ = fmt.Fprint(termsafe.Raw(cmd.OutOrStdout()), "\r\033[K")

		// Calculate throughput
		mbps := float64(p.BytesPerSecond) / (1024 * 1024)

		// Render progress line
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"🚢 Uploading: %d files | %.2f GB | %d chunks | %.1f MB/s | %s elapsed",
			p.FilesProcessed,
			float64(p.BytesProcessed)/(1024*1024*1024),
			p.ChunksCompleted,
			mbps,
			p.ElapsedTime.Round(1000000000), // Round to 1s
		)
	}
}

// textProgressInterval is how often --progress-format text prints a line.
const textProgressInterval = 5 * time.Second

// createUploadProgressFor returns how often create upload reports progress
// under --progress-format format, and the callback it reports to, nil for
// none. tui redraws one line, on a terminal only. #1461: text was accepted and
// did nothing; it prints a plain line to out every textProgressInterval, for
// logs and terminals that can't redraw. json reports the result lines only.
func createUploadProgressFor(cmd *cobra.Command, out io.Writer, format string, quiet, tty bool) (time.Duration, func(pipeline.Progress)) {
	switch {
	case quiet:
	case format == "tui" && tty:
		return 100 * time.Millisecond, createUploadProgress(cmd)
	case format == "text":
		return textProgressInterval, createUploadTextProgress(out)
	}
	return 100 * time.Millisecond, nil
}

// createUploadTextProgress returns the --progress-format text callback: one
// plain line, with no cursor control, per report.
func createUploadTextProgress(w io.Writer) func(pipeline.Progress) {
	return func(p pipeline.Progress) {
		_, _ = fmt.Fprintf(w, "Uploading: %d files, %.2f GB, %d chunks, %.1f MB/s, %s elapsed\n",
			p.FilesProcessed,
			float64(p.BytesProcessed)/(1024*1024*1024),
			p.ChunksCompleted,
			p.BytesPerSecond/(1024*1024),
			p.ElapsedTime.Round(time.Second),
		)
	}
}

// createResumeFound is what `create upload --resume` finds of upload id, the
// upload it resumes: its local resume state, nil when none is saved, and its
// plaintext partial manifest, nil when none is stored (findCreateResume).
// #1795 review round 2: each is read once. The check of the upload's
// encryption and the state it resumes with each read both. done is set when
// the upload already completed, its final manifest stored
// (refuseCompletedResume); partial is nil then.
type createResumeFound struct {
	id      string
	local   *resume.UploadState
	partial *manifest.Manifest
	done    *pipeline.CompletedUploadError
}

// resumedRun is what the record of a create upload --resume that returned
// result books of what the upload's interrupted runs stored, from when the
// first of them started (#2199): its local state's, state, or, with no state
// on this host, its partial manifest's. nil for a run that resumed nothing.
//
// #2307: with no state on this host, a direct upload's files are those its
// partial manifest names stored, as the gate prices them (gateState): the
// run booked only what the resume swept, so the storage S3 billed for the
// rest between the first run and the resume was never booked.
//
// #2365: it is gateState's, so the record books what the gate priced, from
// when. A state that records no StartTime took the partial manifest's start
// here, without the state, so a direct upload booked none of the files the
// state records stored, while the gate, given the state as it was, priced
// none of them as stored, and a chunked upload's record booked what the
// resume found stored from a start the gate didn't price it from.
func (f *createResumeFound) resumedRun(state *resume.UploadState, result *pipeline.Result) *resumedRun {
	return resumedRunOf(f.gateState(state), result)
}

// gateState is the state the gate prices a create upload --resume by
// (resumedLoad, #2199): its local state, state, or, with none on this host,
// what its partial manifest records: when the upload started, and the files
// it names stored. nil for a run that resumes nothing. #2365: a state that
// records no StartTime starts when the partial manifest says, with the
// state's own counts; the state itself isn't changed.
func (f *createResumeFound) gateState(state *resume.UploadState) *resume.UploadState {
	if f == nil || f.partial == nil || f.partial.CreatedAt.IsZero() || (state != nil && !state.StartTime.IsZero()) {
		return state
	}
	if state != nil {
		st := *state
		st.StartTime = f.partial.CreatedAt
		return &st
	}
	st := &resume.UploadState{UploadID: f.id, StartTime: f.partial.CreatedAt} // #2880 review: named, for the gate
	for _, e := range f.partial.Files {
		if e.S3Key != "" {
			st.CompletedFiles++
			st.CompletedBytes += e.Size
		}
	}
	return st
}

// findCreateResume reads upload id's local resume state and plaintext partial
// manifest under bucket/prefix. Either of another source or destination than
// source to bucket/prefix is refused, as the pipeline would refuse it
// (pipeline.ResumeTargetMismatch, #1435); either that can't be read is an
// error, not "none". The local state is saved at once (keepResumedState),
// with a failure warned of on warn.
//
// #2004: an upload that already completed is found so first, and its partial
// manifest isn't read. A resume that can't delete its partial manifest, as a
// ghostship cycle's can't, leaves it beside the final one, which supersedes
// it. A run from another directory was refused for the partial's source,
// "resuming it would add this run's files to it", where the same upload with
// no partial manifest left is settled as completed (settleCompleted).
func findCreateResume(ctx context.Context, warn io.Writer, client *s3.Client, bucket, prefix, source, id string) (*createResumeFound, error) {
	local, err := localResumeState(id, source, bucket, prefix)
	if err != nil {
		return nil, err
	}
	if local != nil && !local.IsComplete() {
		if err := keepResumedState(warn, local); err != nil { // #1924 review rounds 3 and 4
			return nil, err
		}
	}
	check := local
	if check == nil {
		check = &resume.UploadState{UploadID: id, Bucket: bucket, Prefix: prefix}
	}
	if err := refuseCompletedResume(ctx, client, check); err != nil {
		var done *pipeline.CompletedUploadError
		if !errors.As(err, &done) {
			return nil, err
		}
		return &createResumeFound{id: id, local: local, done: done}, nil
	}
	m, err := manifest.DownloadPartialManifestFromS3(ctx, client, bucket, prefix, id)
	switch {
	case manifest.IsNotFound(err):
		m = nil
	case err != nil:
		return nil, fmt.Errorf("read the partial manifest of upload %s to resume it: %w", id, err)
	default:
		// #2403 review item 1: an encrypted partial manifest was looked for
		// only when there was no plaintext one. A plaintext one planted
		// beside an --encrypt-manifest upload's encrypted one, recording no
		// encryption, resumed the upload unencrypted: the rest of its chunks
		// under the bucket's default encryption, over the ones stored under
		// its key, and a plaintext manifest naming every file. An upload with
		// an encrypted partial manifest was started with --encrypt-manifest,
		// whatever is beside it, so it is refused as one, before anything the
		// plaintext one records is taken.
		sealed, err := hasEncryptedPartial(ctx, client, bucket, prefix, id)
		if err != nil {
			return nil, err
		}
		// #2403 review round 2, item 2: unless the local state records that
		// it wasn't; the two then disagree, and the refusal says so.
		if sealed != "" && local != nil && !local.EncryptManifest {
			// Round 3: it isn't a usage error, as the pipeline's isn't: it
			// was exit 2 here, 1 there.
			return nil, pipeline.StrayEncryptedPartial(id, bucket, sealed)
		}
		if sealed != "" {
			return nil, besideEncryptedPartial(id, bucket, sealed, local == nil)
		}
		if err := pipeline.ResumeTargetMismatch(m, source, bucket, prefix); err != nil {
			return nil, fmt.Errorf("refusing to resume: %w; resuming it would add this run's files to it. "+
				"Resume it with the source and destination it was started with, or start a new upload", err)
		}
		// #2132 review: v0.44.0 and v0.44.1 stored the partial manifest of
		// an upload of --prefix /x under x/uploads/<id>/, its chunks under
		// /x/uploads/<id>/.
		if err := pipeline.RefuseStrayPrefix(m, bucket, "its partial manifest"); err != nil {
			return nil, err
		}
	}
	return &createResumeFound{id: id, local: local, partial: m}, nil
}

// encryption returns the encryption upload f.id was started with, as
// the state resumeEncryptionOr checks a resume's settings against (#1624):
// what its partial manifest records, which its final manifest keeps, or, when
// it has none because it was interrupted before the first save, what its local
// resume state records. Nil when neither is there; the resume then starts the
// upload afresh under the ID.
//
// #1624 review:
//   - An upload of another source or destination than source to
//     bucket/prefix is refused for that first, as the pipeline would refuse
//     it (pipeline.ResumeTargetMismatch, #1435), not for its key.
//   - An upload with only an encrypted partial manifest (--encrypt-manifest),
//     resumed where its local state isn't, records EncryptManifest, with no
//     SourceDir.
//   - A local state that can't be read is an error, not "no state": taking
//     it for none stored the rest under the bucket's default encryption.
//     The not-found predicate is the pipeline's too (isNoSuchKeyErr).
//
// #1624 review, round 2:
//   - A local state of another source or destination is refused as a partial
//     manifest of one is (localResumeState). Its source wasn't compared.
//   - A partial manifest that records no encryption says nothing of the key,
//     so the local state's is taken. It was taken for none, and the rest
//     stored without the key. A local state that records other encryption
//     than the partial manifest is refused: which the upload was started
//     with can't be told.
//   - The bool is set when only an encrypted partial manifest records the
//     upload (no local state), so the refusal can say where to resume it.
func (f *createResumeFound) encryption(ctx context.Context, client *s3.Client, bucket, prefix string) (*resume.UploadState, bool, error) {
	id, local, m := f.id, f.local, f.partial
	if m != nil {
		e := m.Encryption
		if e == nil {
			if local != nil {
				return local, false, nil
			}
			return &resume.UploadState{UploadID: id}, false, nil
		}
		recorded := &resume.UploadState{UploadID: id, KMSKeyID: e.DataKMSKeyID, EncryptManifest: e.ManifestEncrypted}
		if local != nil && (local.KMSKeyID != recorded.KMSKeyID || local.EncryptManifest != recorded.EncryptManifest) {
			return nil, false, fmt.Errorf("refusing to resume: upload %s's partial manifest records %s, and its local "+
				"resume state %s, so the encryption it was started with can't be told; start a new upload instead "+
				"(without --resume)", id, describeEncryption(recorded), describeEncryption(local))
		}
		return recorded, false, nil
	}
	if local != nil {
		return local, false, nil
	}
	sealed, err := hasEncryptedPartial(ctx, client, bucket, prefix, id)
	switch {
	case err != nil:
		return nil, false, err
	case sealed != "":
		return &resume.UploadState{UploadID: id, EncryptManifest: true}, true, nil
	}
	return nil, false, nil
}

// besideEncryptedPartial is create upload's refusal to resume upload id,
// whose partial manifest is encrypted, at key sealed in bucket, where a
// plaintext one is stored beside it (#2403 review item 1). remote is set
// when this host holds no resume state of it.
func besideEncryptedPartial(id, bucket, sealed string, remote bool) error {
	where := ""
	if remote {
		where = " on the host that started it, which holds its resume state"
	}
	return fmt.Errorf("%w: upload %s was started with --encrypt-manifest, which create upload doesn't take: its partial "+
		"manifest is encrypted, s3://%s/%s. The plaintext partial manifest beside it (%s) is not read: an "+
		"--encrypt-manifest upload's partial manifest has been encrypted since v0.43.0 (#913), and nothing "+
		"authenticates a plaintext one, which anyone who may write to the bucket can store. Resumed on it, the upload "+
		"would store the rest of its chunks and its manifest unencrypted. Resume it with `cargoship resume %s`%s",
		ErrUsage, id, bucket, sealed, manifest.PartialManifestFileNameGZ, shellArg(id), where)
}

// state returns the local resume state of upload f.id, which `create upload
// --resume` resumes, for the checks and the settings it resumes the upload
// with (#1740); nil when none is saved. Without one, an upload that is a
// version of a dataset after its first (one that builds on another, or is
// numbered after one) is refused with ErrUsage: its partial manifest records
// the version, but not the files it changes, so create upload stored the
// whole tree as that version, nor how the version it builds on was when it
// started. It is resumed where its state is, with `cargoship resume`.
func (f *createResumeFound) state() (*resume.UploadState, error) {
	id, m := f.id, f.partial
	switch {
	case f.local != nil:
		return f.local, nil
	case m == nil, m.PreviousManifestID == "" && m.VersionOrdinal <= 1:
		return nil, nil
	}
	what := fmt.Sprintf("version %d of dataset %s", m.VersionOrdinal, m.DatasetID)
	if m.PreviousManifestID != "" {
		what += ", built on upload " + m.PreviousManifestID
	}
	return nil, fmt.Errorf("%w: upload %s is %s, and its local resume state isn't on this host. That state records the "+
		"files the version changes, and how the version it builds on was when the upload started, so create upload "+
		"can't resume it as that version; resume it with `cargoship resume %s` on the host that started it, or run the "+
		"same command without --resume to start a new upload", ErrUsage, id, what, shellArg(id))
}

// transferMode is the transfer mode upload f.id resumes in (#1798 review
// round 2), in the pipeline's order, so the two can't disagree: what its
// partial manifest shows stored, chunked for a chunk and direct for a stored
// file, as the pipeline keeps it (keepStoredTransferMode), or else its local
// state's (pipeline.KeepTransferMode). It is "" when neither tells, and the
// resume then chooses. #1844 item 5: from what findCreateResume read; it read
// both again. #1795 review round 4: the state came first, so a state saying
// chunked beside a partial manifest of direct files took --shards, said it
// packed every file into chunks, and resumed direct.
func (f *createResumeFound) transferMode() string {
	if mode := partialTransferMode(f.partial); mode != "" {
		return mode
	}
	if f.local != nil && f.local.Settings != nil {
		return f.local.Settings.TransferMode
	}
	return ""
}

// keptFrom is the state `create upload --resume` checks its flags against
// (keptOnResume, #1887): upload f.id's local resume state, which records its
// storage class, shard count and settings, or else started, the encryption
// its partial manifest records (encryption). When both are there they record
// the same encryption, since encryption refuses one that doesn't.
//
// Without the local state the shard count is the one the partial manifest
// records, which the pipeline keeps (keepStoredShardCount), so a --shards
// that names another is refused, as with the state (#1895 review round 2): it
// was accepted, and ignored. #1896: and the class is the one the objects the
// upload stored are in (listedClasses, partialOnlyClass), since no manifest
// records it. It was --storage-class's, so the rest of a GLACIER upload went
// to STANDARD, as on another host. storageClass is --storage-class's, and
// classSet whether it was passed; warn takes partialOnlyClass's warnings.
func (f *createResumeFound) keptFrom(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string,
	started *resume.UploadState, storageClass string, classSet bool, warn io.Writer) (*resume.UploadState, error) {
	if f.local != nil {
		return f.local, nil
	}
	if f.partial == nil {
		return started, nil
	}
	classes, err := listedClasses(ctx, client, bucket, prefix, f.id)
	kept, err := partialOnlyClass(started, classes, err, storageClass, classSet, warn)
	if err != nil {
		return nil, err
	}
	if f.partial.ShardCount > 0 {
		withCount := *kept
		withCount.ShardCount = f.partial.ShardCount
		kept = &withCount
	}
	return kept, nil
}

// listedClasses returns the storage classes the data objects of upload id
// under bucket/prefix are stored in, sorted: its chunks (shard-N/) and its
// direct objects (files/), as a listing of the upload reports them (#1896),
// in the pass the key check shares (listedUpload). One listing request per
// 1,000 objects reads them all; an object S3 reports in no class is STANDARD.
func listedClasses(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix, id string) ([]string, error) {
	sc, err := listedUpload(ctx, client, bucket, prefix, id)
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(sc.classes)), nil
}

// partialOnlyClass returns started, the encryption a `create upload --resume`
// found upload started.UploadID with by its partial manifest alone, with the
// storage class the objects it stored are in (classes, listed with listErr),
// for keptOnResume to keep, and to refuse a --storage-class that names another
// (#1896). storageClass is --storage-class's, and classSet whether it was
// passed. It is never guessed:
//   - Nothing stored yet: there is nothing to keep, so the state records none
//     and --storage-class's is taken.
//   - A listing that fails: with --storage-class, which then names the class,
//     a warning on warn; without it, an error (exit 1).
//
// #1957 review round 3 (I1): the listing shows the class each object is in
// now, and a lifecycle rule moves objects to colder classes (CargoShip's own
// templates move chunks to GLACIER_IR at 30 days and DEEP_ARCHIVE at 180). No
// manifest records the class each chunk was written in, so a stalled upload's
// listing can show classes it wasn't written in. It exited 2 blaming
// --auto-tier, or refused the --storage-class it was started with. Now:
//   - A --storage-class whose objects lifecycle can have moved into every
//     class listed (lifecycleMoves) is kept: the rest is stored in it. A
//     listed class other than it gets a warning that lifecycle may have moved
//     those objects, or the upload was --auto-tier.
//   - Without --storage-class, one class is kept, with a warning when it is
//     one a lifecycle rule moves objects into (any but STANDARD).
//   - Objects in more than one class, without --storage-class, or with one
//     that no lifecycle rule moves objects from into all of them, exit 2: an
//     --auto-tier upload's tiers are recorded only in its local state, and
//     the class is never guessed. The message names both causes, and the
//     --storage-class that resumes it (lifecycleSource), when one does: a
//     class a lifecycle rule moves objects from into all of them, a lower
//     bound of the class the upload was started in. Round 4 (F1): S3's
//     transitions (lifecycleMoves) aren't a line, so for some listings no
//     listed class is one, and the class named is unlisted.
//
// A tiered upload whose stored objects are all in one class so far can't be
// told from an untiered one: the rest goes to that class.
func partialOnlyClass(started *resume.UploadState, classes []string, listErr error, storageClass string, classSet bool,
	warn io.Writer) (*resume.UploadState, error) {
	id := started.UploadID
	kept := func(class string) *resume.UploadState {
		return &resume.UploadState{UploadID: id, KMSKeyID: started.KMSKeyID, EncryptManifest: started.EncryptManifest,
			StorageClass: class}
	}
	switch {
	case listErr != nil && classSet:
		_, _ = fmt.Fprintf(warn, "⚠️  Upload %s has no local resume state here, and its storage class couldn't be checked (%v): "+
			"the rest is stored in the --storage-class given, which must be the class it was started in\n", id, listErr)
		return started, nil
	case listErr != nil:
		return nil, fmt.Errorf("upload %s has no local resume state here, and its stored objects couldn't be listed to find "+
			"the storage class it was started in: %w. Pass --storage-class CLASS naming that class, or run it without "+
			"--resume to start a new upload", id, listErr)
	case len(classes) == 0:
		return started, nil
	case classSet && lifecycleMovesAll(storageClass, classes):
		if moved := slices.DeleteFunc(slices.Clone(classes), func(c string) bool { return c == storageClass }); len(moved) > 0 {
			// Round 4: all of them, when none is in --storage-class.
			some := "some of its stored objects are in"
			if len(moved) == len(classes) {
				some = "its stored objects are all in"
			}
			_, _ = fmt.Fprintf(warn, "⚠️  Upload %s has no local resume state here, and %s %s, not --storage-class %s: "+
				"a lifecycle rule may have moved them, or it was started with --auto-tier, which create upload doesn't "+
				"take. The rest is stored in %s\n", id, some, joinAnd(moved), storageClass, storageClass)
		}
		return kept(storageClass), nil
	case len(classes) == 1 && !classSet:
		if classes[0] != string(types.StorageClassStandard) {
			_, _ = fmt.Fprintf(warn, "⚠️  Upload %s has no local resume state here, and its stored objects are all in %s, so "+
				"the rest is stored in %s. A lifecycle rule may have moved them there from the class the upload was started "+
				"in; if so, pass --storage-class naming that class\n", id, classes[0], classes[0])
		}
		return kept(classes[0]), nil
	case len(classes) == 1:
		// keptOnResume refuses the --storage-class, naming the listed class.
		return kept(classes[0]), nil
	}
	// #1957 review round 3: the refusal names the --storage-class that resumes
	// it, so a lifecycle-moved upload is resumed by running it again.
	resumeIt := "No lifecycle rule moves objects from one class into all of them"
	switch from, unlisted := lifecycleSource(classes); {
	case from != "" && unlisted:
		// Round 4 (F1): no listed class is one lifecycle moves objects from
		// into the others, as GLACIER_IR and ONEZONE_IA aren't.
		resumeIt = fmt.Sprintf("If a lifecycle rule moved them, resume it with --storage-class %s or a warmer class, "+
			"the class it was started in: a lifecycle rule moves objects from %s into each of them, and from none of "+
			"them into %s", from, from, plural(len(classes)-1, "the other", "all the others"))
	case from != "":
		// Round 4 (Low 4): the class named is a lower bound.
		resumeIt = fmt.Sprintf("If a lifecycle rule moved them, resume it with --storage-class %s, or the class the "+
			"upload was started in, if warmer (a lifecycle rule moves objects only to colder classes)", from)
	}
	if classSet {
		return nil, fmt.Errorf("%w: upload %s stores its objects in %s, and a lifecycle rule moves no object stored in "+
			"--storage-class %s to all of them, so it wasn't started in %s: it was started in another class, or with "+
			"--auto-tier, which create upload doesn't take. %s. An --auto-tier upload's tiers are recorded only in its "+
			"local resume state, so resume one with `cargoship resume %s` on the host that started it. Or run it without "+
			"--resume to start a new upload", ErrUsage, id, joinAnd(classes), storageClass, storageClass, resumeIt,
			shellArg(id))
	}
	return nil, fmt.Errorf("%w: upload %s stores its objects in %s: it was started with --auto-tier, which picks each "+
		"one's class, or a lifecycle rule moved some of them. %s. An --auto-tier upload's tiers are recorded only in its "+
		"local resume state, so resume one with `cargoship resume %s` on the host that started it. Or run it without "+
		"--resume to start a new upload", ErrUsage, id, joinAnd(classes), resumeIt, shellArg(id))
}

// lifecycleOrder lists the classes S3's lifecycle rules move objects
// between, warmest first (#1957 review round 3).
var lifecycleOrder = []string{
	string(types.StorageClassStandard), string(types.StorageClassStandardIa),
	string(types.StorageClassIntelligentTiering), string(types.StorageClassOnezoneIa),
	string(types.StorageClassGlacierIr), string(types.StorageClassGlacier), string(types.StorageClassDeepArchive),
}

// lifecycleMoves is the classes a lifecycle rule can move an object stored in
// each class to, as S3's "Supported lifecycle transitions" lists them (#1957
// review round 4, F1). They aren't a line: ONEZONE_IA and GLACIER_IR move to
// GLACIER and DEEP_ARCHIVE only, so neither to the other. INTELLIGENT_TIERING
// is its Frequent and Infrequent Access tiers'. A class with no entry moves
// nowhere.
var lifecycleMoves = map[string][]string{
	string(types.StorageClassStandard): {string(types.StorageClassStandardIa), string(types.StorageClassIntelligentTiering),
		string(types.StorageClassOnezoneIa), string(types.StorageClassGlacierIr), string(types.StorageClassGlacier),
		string(types.StorageClassDeepArchive)},
	string(types.StorageClassStandardIa): {string(types.StorageClassIntelligentTiering), string(types.StorageClassOnezoneIa),
		string(types.StorageClassGlacierIr), string(types.StorageClassGlacier), string(types.StorageClassDeepArchive)},
	string(types.StorageClassIntelligentTiering): {string(types.StorageClassOnezoneIa), string(types.StorageClassGlacierIr),
		string(types.StorageClassGlacier), string(types.StorageClassDeepArchive)},
	string(types.StorageClassOnezoneIa): {string(types.StorageClassGlacier), string(types.StorageClassDeepArchive)},
	string(types.StorageClassGlacierIr): {string(types.StorageClassGlacier), string(types.StorageClassDeepArchive)},
	string(types.StorageClassGlacier):   {string(types.StorageClassDeepArchive)},
}

// lifecycleMovesAll reports whether every class in classes is from, or one a
// lifecycle rule can move an object stored in from to (lifecycleMoves).
func lifecycleMovesAll(from string, classes []string) bool {
	for _, c := range classes {
		if c != from && !slices.Contains(lifecycleMoves[from], c) {
			return false
		}
	}
	return true
}

// lifecycleSource returns a class a lifecycle rule can have moved objects from
// into every class in classes: the --storage-class that partialOnlyClass keeps
// for them, which a refusal names. It is one of classes when one is (at most
// one can be: no rule moves an object back). Else it is the coldest class
// that is (unlisted true): for GLACIER_IR and ONEZONE_IA, INTELLIGENT_TIERING,
// though STANDARD_IA and STANDARD are too. It is "" when no class is, as when
// a class no rule moves objects into is listed beside another.
func lifecycleSource(classes []string) (class string, unlisted bool) {
	if len(classes) == 1 {
		return classes[0], false
	}
	for _, c := range classes {
		if lifecycleMovesAll(c, classes) {
			return c, false
		}
	}
	for i := len(lifecycleOrder) - 1; i >= 0; i-- {
		if lifecycleMovesAll(lifecycleOrder[i], classes) {
			return lifecycleOrder[i], true
		}
	}
	return "", false
}

// joinAnd joins items as a list in a sentence: "a", "a and b", "a, b and c".
func joinAnd(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// directChunkFlagsError is the refusal of chunkFlags, the chunk flags
// `create upload --resume` was given, for upload id, which stores each file
// as its own object (#1798 review round 2, #1856): a resume keeps the mode
// the upload started in (#1282), so they can't apply. Upload refuses them so
// (#1461).
func directChunkFlagsError(id string, chunkFlags []string) error {
	return directChunkFlagsErrorOr(id, chunkFlags, createRestart)
}

// createRestart is how `create upload` starts a new upload instead of a
// resume it refuses: it has no --force-restart.
const createRestart = "or run without --resume to start a new upload"

// directChunkFlagsErrorOr is directChunkFlagsError for a command whose
// refusals name restart as the way to start a new upload instead: upload's
// --force-restart (keptOnResume, #1461), or create upload's run without
// --resume.
func directChunkFlagsErrorOr(id string, chunkFlags []string, restart string) error {
	return fmt.Errorf("%w: upload %s stores each file as its own object, in no chunk, and %s %s chunks; "+
		"resume it without them, %s",
		ErrUsage, id, strings.Join(chunkFlags, ", "), shapesVerb(chunkFlags), restart)
}

// keepListedResumeMode is listedResumeMode for `create upload --resume` of
// upload id: config keeps the mode the listing found.
func keepListedResumeMode(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix, id string,
	chunkFlags []string, config *pipeline.PipelineConfig) error {
	mode, listed, err := listedResumeMode(ctx, client, bucket, prefix, id, chunkFlags, createRestart)
	if listed {
		pipeline.KeepListedTransferMode(config, id, mode)
	}
	return err
}

// listedModeUnknownError is the refusal of chunkFlags for upload id when
// nothing records how it stores its files and its objects can't be listed to
// tell (#1856 review round 1). The flags apply only to a chunked upload, and
// a resume that packed a direct upload's rest into chunks left the objects
// it had stored named by no manifest, and billed. It exits 1, not 2: the
// flags may be right, and the listing is what failed.
func listedModeUnknownError(id string, chunkFlags []string, err error) error {
	them := plural(len(chunkFlags), "it", "them")
	return fmt.Errorf("resume refused: nothing here records how upload %s stores its files, and its objects can't be "+
		"listed to tell: %w. %s %s chunks, which a direct upload has none of, so the resume can't take %s. Resume it "+
		"without %s, or fix the listing and run the same command again",
		id, err, strings.Join(chunkFlags, ", "), shapesVerb(chunkFlags), them, them)
}

// warnChunkSizeUnrecorded warns on w, for a resume of an upload found by its
// partial manifest alone, that nothing here records the chunk size it was
// started with (#1975 review): its local resume state does, and the partial
// manifest doesn't. Without --chunk-size-mb, flagSet false, the rest is
// packed in adaptive sizes, so the chunks it stored are found only if it was
// packed so too.
func (f *createResumeFound) warnChunkSizeUnrecorded(w io.Writer, flagSet bool) {
	if f.local != nil || flagSet || f.partial == nil || len(f.partial.Chunks) == 0 {
		return
	}
	n := len(f.partial.Chunks)
	_, _ = fmt.Fprintf(w, "⚠️  Upload %s has no local resume state here, and its partial manifest doesn't record the chunk "+
		"size it was started with, so the rest is packed in adaptive sizes. If it was started with --chunk-size-mb, "+
		"the %d %s it stored %s none of this run's, and their files are stored again: pass the same --chunk-size-mb "+
		"to resume it\n", f.id, n, plural(n, "chunk", "chunks"), plural(n, "matches", "match"))
}

// createResumeAsked is what the flags of a `create upload --resume` ask of
// the upload it resumes, local being its local resume state, nil when none is
// saved (#1887). create upload takes no --auto-tier and no --tier-* flag, and
// resumes an --auto-tier upload tiered by the state's settings, so the flags
// ask for --auto-tier when the state records it. --shards asks for a shard
// count only when it is passed: its default is no choice. The chunk flags were
// checked against the transfer mode the upload resumes in, as the pipeline
// keeps it (createResumeFound.transferMode), which the local state's may not
// be, so they aren't asked here.
func createResumeAsked(cmd *cobra.Command, local *resume.UploadState, enc encryptionFlags, storageClass string) resumeAsked {
	shards := 0
	if cmd.Flags().Changed("shards") {
		shards, _ = cmd.Flags().GetInt("shards")
	}
	project, _ := cmd.Flags().GetString("project")
	chunkSizeMB, _ := cmd.Flags().GetInt64("chunk-size-mb")
	return resumeAsked{by: resumeByCreate, encryption: enc, storageClass: storageClass,
		autoTier: local != nil && local.Settings != nil && local.Settings.Tier != nil,
		changed:  cmd.Flags().Changed, shardCount: shards, project: project,
		chunkSizeMB: int(chunkSizeMB), noLocalState: local == nil}
}

// localResumeState returns upload id's local resume state, nil when none is
// saved (#1624 review). One of another source than source, or to another
// bucket or prefix, is refused as pipeline.ResumeTargetMismatch refuses a
// partial manifest of one (#1435); one that can't be read is an error, not
// "no state". So is one whose prefix is a pipeline.StrayPrefix (#2132
// review): that check compares normalized prefixes, so a state saved with
// "/x" or "x//" was kept and resumed under x.
func localResumeState(id, source, bucket, prefix string) (*resume.UploadState, error) {
	st, err := resume.LoadState(id)
	switch {
	case errors.Is(err, resume.ErrStateNotFound):
		return nil, nil
	case errors.Is(err, resume.ErrInvalidUploadID):
		return nil, fmt.Errorf("%w: --upload-id: %w", ErrUsage, err)
	case err != nil:
		return nil, fmt.Errorf("read the resume state of upload %s to resume it with its encryption: %w", id, err)
	}
	recorded := &manifest.Manifest{UploadID: id, SourcePath: st.SourceDir, Bucket: st.Bucket, Prefix: st.Prefix}
	if err := pipeline.ResumeTargetMismatch(recorded, source, bucket, prefix); err != nil {
		return nil, fmt.Errorf("refusing to resume: %w, as its local resume state records; resuming it would add this "+
			"run's files to it. Resume it with the source and destination it was started with, or start a new upload", err)
	}
	if err := pipeline.RefuseStrayPrefix(recorded, bucket, "its local resume state"); err != nil {
		return nil, err
	}
	return st, nil
}

// describeEncryption says what encryption st records, for a refusal.
func describeEncryption(st *resume.UploadState) string {
	switch {
	case st.KMSKeyID == "":
		return "no KMS key"
	case st.EncryptManifest:
		return "KMS key " + st.KMSKeyID + " and an encrypted manifest"
	}
	return "KMS key " + st.KMSKeyID
}

// hasEncryptedPartial reports whether upload id has an encrypted partial
// manifest under bucket/prefix, at either key layout (#1012), with HEAD
// requests: create upload can't read one (it takes no --encrypt-manifest).
// #1624 review: a HEAD S3 refuses doesn't show there is none, so it is an
// error. It counted as none, and the rest was stored without the key the
// upload may have been started with. It returns the key of the one found,
// "" when there is none.
func hasEncryptedPartial(ctx context.Context, client *s3.Client, bucket, prefix, id string) (string, error) {
	for _, base := range manifest.UploadsPrefixes(prefix) {
		key := base + id + "/" + manifest.PartialEncryptedManifestFileNameGZ
		_, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		switch {
		case err == nil:
			return key, nil
		case !manifest.IsNotFound(err):
			return "", fmt.Errorf("HEAD s3://%s/%s to resume upload %s with its encryption: %w; the encryption it "+
				"was started with can't be told without it", bucket, key, id, err)
		}
	}
	return "", nil
}

// storedKeyAPI is what refuseKeyOnlyTheObjectsShow reads S3 with: a listing
// of an upload, a HEAD of an object it stored, and the bucket's default
// encryption.
type storedKeyAPI interface {
	s3.ListObjectsV2APIClient
	s3.HeadObjectAPIClient
	GetBucketEncryption(ctx context.Context, in *s3.GetBucketEncryptionInput,
		opts ...func(*s3.Options)) (*s3.GetBucketEncryptionOutput, error)
}

// keyResolverAPI is the KMS requests refuseKeyOnlyTheObjectsShow resolves an
// alias with: DescribeKey, and, for a role that may store under a key but
// not describe it, a data key generated under the alias, as
// encryption.ResolveKey generates one.
type keyResolverAPI interface {
	DescribeKey(ctx context.Context, in *kms.DescribeKeyInput, opts ...func(*kms.Options)) (*kms.DescribeKeyOutput, error)
	encryption.KMSClient
}

// awsManagedS3Key is the alias of the AWS managed key S3 stores an object
// under for SSE-KMS that names no key.
const awsManagedS3Key = encryption.AWSManagedS3Key

// keyCheckSample is how many of the data objects an upload stored
// refuseKeyOnlyTheObjectsShow reads, at most (#2403 review round 3).
const keyCheckSample = 8

// storedObject is a data object an upload stored, as
// refuseKeyOnlyTheObjectsShow read it: the KMS key it is stored under, ""
// for none, or err, when it couldn't be read.
type storedObject struct {
	key, kmsKey string
	err         error
}

// refuseKeyOnlyTheObjectsShow refuses, with ErrUsage, to resume upload f.id
// storing the rest of it under runKey ("" for none, the bucket's default
// encryption) when an object it stored is under a KMS key runKey isn't
// (#2403 review round 2, item 1). It is called when this host holds no
// local resume state of the upload, so nothing but its partial manifest, if
// it has one, records the key it was started with, and anyone who may write
// to the bucket can store that. So for an --encrypt-manifest upload whose
// encrypted partial manifest was deleted, with a plaintext one stored in its
// place or with nothing, and for a run killed after its first chunk and
// before its first partial-manifest save. Either resumed without the key:
// the run took "no saved progress", or the key the plaintext one records,
// stored the rest without the upload's key, and wrote a plaintext manifest
// naming every file. Only the objects show the key then, as only they show
// the transfer mode (#1856) and the storage class (#1896).
//
// #2403 review round 3: they are judged against the key the run takes,
// also one a partial manifest records, which was taken as the upload's.
// Up to keyCheckSample of them are read (storedDataKeys), the oldest chunks
// first, not the first one a listing finds, which an object stored since,
// outside KMS, where its key sorts first, stood in for. An object under a
// key the run won't use refuses the resume, whatever --kms-key-id says.
//
// When some can't be checked, and none shows another key, the resume is
// refused (exit 1), as a listing for the class is (#1896), unless keySet:
// --kms-key-id names the key the rest is stored under, "" for none, and the
// resume goes on, warned on warn that they weren't checked. The checks fail
// for a role that may not list the upload (s3:ListBucket), HEAD an object
// (s3:GetObject), read the bucket's default encryption
// (s3:GetEncryptionConfiguration) or resolve an alias (kms:DescribeKey), as
// the AWS managed key's, and for an object stored under SSE-C, whose HEAD S3
// refuses without its key, which anyone who may write to the bucket can
// store. Round 3: a default or an alias that couldn't be read was taken as
// another key, exit 2, which nothing got past, so a keyless upload in an
// SSE-KMS-default bucket couldn't be resumed by a role without them.
//
// #2403 review round 4: that refusal, and the warning, named only what
// failed, though an object was read under a KMS key, and offered
// --kms-key-id "", which stores the rest outside that key. They name the
// object and its key now, and say when "" is right.
func (f *createResumeFound) refuseKeyOnlyTheObjectsShow(ctx context.Context, client storedKeyAPI, keys keyResolverAPI,
	bucket, prefix, runKey string, keySet bool, warn io.Writer) error {
	objects, unchecked := storedDataKeys(ctx, client, bucket, prefix, f.id)
	run := &runStore{client: client, keys: keys, bucket: bucket, key: runKey, id: f.id}
	var shown *storedObject // the first object under a KMS key the run couldn't be judged against
	for _, o := range objects {
		if o.err == nil && o.kmsKey != "" {
			other, err := run.stores(ctx, o.kmsKey)
			switch {
			case err == nil && other != nil:
				return f.keyShownRefusal(bucket, o, other)
			case err != nil && shown == nil:
				o.err, shown = err, &o
			}
		}
		if unchecked == nil {
			unchecked = o.err
		}
	}
	if shown != nil {
		unchecked = shown.err
	}
	switch {
	case unchecked == nil:
		return nil
	case keySet && shown != nil:
		_, _ = fmt.Fprintf(warn, "⚠️  Upload %s has no local resume state here, and s3://%s/%s is under KMS key %s, "+
			"which couldn't be checked against how the rest is stored (%v): the rest is stored as --kms-key-id says\n",
			f.id, bucket, shown.key, shown.kmsKey, unchecked)
		return nil
	case keySet:
		_, _ = fmt.Fprintf(warn, "⚠️  Upload %s has no local resume state here, and the encryption of the objects it "+
			"stored couldn't be checked (%v): the rest is stored as --kms-key-id says\n", f.id, unchecked)
		return nil
	}
	return f.keyUnchecked(bucket, shown, unchecked)
}

// partialKey is the KMS key upload f's partial manifest records, "" for
// none or no partial manifest.
func (f *createResumeFound) partialKey() string {
	if f.partial == nil || f.partial.Encryption == nil {
		return ""
	}
	return f.partial.Encryption.DataKMSKeyID
}

// recordedKey is how refuseKeyOnlyTheObjectsShow's refusals say what upload
// f's partial manifest records of its key.
func (f *createResumeFound) recordedKey() string {
	switch k := f.partialKey(); {
	case f.partial == nil:
		return "it has no partial manifest"
	case k == "":
		return "its partial manifest records no key, and anyone who may write to the bucket can store one that doesn't"
	default:
		return "its partial manifest, which anyone who may write to the bucket can store, records KMS key " + k
	}
}

// keyShownRefusal is refuseKeyOnlyTheObjectsShow's refusal of upload f,
// which stored o in bucket under a KMS key the run won't store the rest of
// it under, as other says. #2403 review round 4: it named a cause that
// can't be with a partial manifest, and named an alias's key only by the
// alias; it says what each may be now, and that a key changed since is.
func (f *createResumeFound) keyShownRefusal(bucket string, o storedObject, other *runMismatch) error {
	here := ""
	cause := "It may have been started with --encrypt-manifest and its encrypted partial manifest replaced by the one there."
	if f.partial == nil {
		here = fmt.Sprintf(", or, if it was started without --encrypt-manifest, here with --kms-key-id %s", o.kmsKey)
		cause = "It may have been started with --encrypt-manifest and its encrypted partial manifest deleted, or " +
			"interrupted before its first partial-manifest save."
	}
	return fmt.Errorf("%w: upload %s stored s3://%s/%s under KMS key %s, and nothing else records the key it was "+
		"started with: its local resume state isn't on this host, and %s. This run would store the rest of it %s, and "+
		"its manifest, which names every file, in plaintext. %s%s Resume it with `cargoship resume %s` on the host "+
		"that started it, which holds its resume state%s; or run the same command without --resume to start a new "+
		"upload", ErrUsage, f.id, bucket, o.key, o.kmsKey, f.recordedKey(), other.under, cause, other.changed, shellArg(f.id), here)
}

// keyUnchecked is refuseKeyOnlyTheObjectsShow's refusal of upload f, the
// encryption of whose objects can't be checked, for cause: shown, when an
// object in bucket was read under a KMS key that couldn't be judged
// against how the run stores the rest. It isn't a usage error: the reads
// that failed, or --kms-key-id, get past it.
//
// #2403 review round 5, item 1: create upload writes no encrypted manifest,
// so the --kms-key-id it offers is the way past only for an upload started
// without --encrypt-manifest. It offered the key its objects are under
// without saying so, and an --encrypt-manifest upload resumed with it wrote
// its manifest in plaintext, with no warning. Only an encrypted partial
// manifest tells that the upload was started with --encrypt-manifest, and
// there is none here: findCreateResume refuses one before this is reached.
func (f *createResumeFound) keyUnchecked(bucket string, shown *storedObject, cause error) error {
	plain := fmt.Sprintf("Pass --kms-key-id only for an upload started without --encrypt-manifest: create upload "+
		"writes its manifest, which names every file, in plaintext, and nothing here tells whether it was started "+
		"with --encrypt-manifest, as only its encrypted partial manifest would, and none is here; resume an upload "+
		"started with it with `cargoship resume %s` on the host that started it", shellArg(f.id))
	if shown == nil {
		pass := `--kms-key-id naming the key it was started with, or --kms-key-id "" if it was started without one`
		switch k := f.partialKey(); {
		case f.partial == nil:
		case k == "":
			pass = `--kms-key-id "", as its partial manifest records no key`
		default:
			pass = "--kms-key-id " + k + ", the key its partial manifest records"
		}
		return fmt.Errorf("refusing to resume upload %s: nothing else records the key it was started with: its local "+
			"resume state isn't on this host, and %s; and the encryption of the objects it stored, which shows the key, "+
			"can't be checked: %w. Resume it with `cargoship resume %s` on the host that started it, or grant what the "+
			"check takes and run the same command again, or run it with %s, which stores the rest unchecked. %s",
			f.id, f.recordedKey(), cause, shellArg(f.id), pass, plain)
	}
	k := shown.kmsKey
	var pass string
	switch r := f.partialKey(); {
	case f.partial == nil:
		pass = fmt.Sprintf("--kms-key-id %s, the key its objects are under, if it was started with that key and "+
			`without --encrypt-manifest, or with --kms-key-id "" only if %s is the key the bucket's default encryption `+
			"stores objects under", k, k)
	case r == "":
		pass = fmt.Sprintf(`--kms-key-id "" only if %s is the key the bucket's default encryption stores objects `+
			"under, as its partial manifest records no key", k)
	default:
		pass = fmt.Sprintf("--kms-key-id %s, the key its partial manifest records, only if that names %s", r, k)
	}
	return fmt.Errorf("refusing to resume upload %s: nothing else records the key it was started with: its local "+
		"resume state isn't on this host, and %s; and s3://%s/%s is under KMS key %s, which can't be checked against "+
		"how this run would store the rest of it: %w. Resume it with `cargoship resume %s` on the host that started "+
		"it, or grant what the check takes and run the same command again, or run it with %s, which stores the rest "+
		"unchecked. %s", f.id, f.recordedKey(), bucket, shown.key, k, cause, shellArg(f.id), pass, plain)
}

// runStore is how a resume stores the rest of upload id in bucket: under
// KMS key key, or, for "", under the bucket's default encryption, which is
// read once, when an object under a KMS key is judged against it.
type runStore struct {
	client          storedKeyAPI
	keys            keyResolverAPI
	bucket, key, id string

	read            bool
	defKey, defDesc string
	defErr          error
	resolved        map[string]resolution
}

// resolution is what runStore.resolve resolved a key name to.
type resolution struct {
	arn string
	err error
}

// runMismatch is how a run would store the rest of an upload, when that
// isn't under the KMS key an object the upload stored is under: under, and,
// when the key it names may have changed since the upload was started,
// changed, which says what to do then (#2403 review round 4).
type runMismatch struct {
	under, changed string
}

// stores returns nil when the run stores the rest under stored, the KMS key
// S3 reports an object stored under, and otherwise how it stores the rest.
// err is set when that can't be told.
//
// #2403 review round 4: an alias names a key in its own account and region,
// so one named elsewhere than stored is another key, which takes no KMS
// request to tell (elsewhere). A partial manifest planted with such an
// alias, whose key KMS wouldn't describe, was refused only as unchecked,
// which the --kms-key-id it named got past.
func (r *runStore) stores(ctx context.Context, stored string) (*runMismatch, error) {
	named, under, changed := r.key, "under KMS key "+r.key, ""
	if r.key == "" {
		if !r.read {
			r.read = true
			r.defKey, r.defDesc, r.defErr = bucketDefaultKey(ctx, r.client, r.bucket)
		}
		if r.defErr != nil {
			return nil, r.defErr
		}
		named, under = r.defKey, "with no KMS key, under the bucket's default encryption, "+r.defDesc
		// #2403 review round 6, nit 1: create upload writes its manifest in
		// plaintext, so the advice holds, read alone, only for an upload
		// started without --encrypt-manifest.
		changed = fmt.Sprintf(" If it was started without --encrypt-manifest, and the bucket's default encryption "+
			"was SSE-KMS under %s then, set it back while it resumes here.", stored)
	}
	switch {
	case encryption.SameKey(stored, named):
		return nil, nil
	case named == "", elsewhere(stored, named):
		return &runMismatch{under: under, changed: changed}, nil
	}
	a, err := r.resolve(ctx, stored)
	if err != nil {
		return nil, err
	}
	b, err := r.resolve(ctx, named)
	if err != nil {
		return nil, err
	}
	if encryption.SameKey(a, b) {
		return nil, nil
	}
	if b != named {
		under += " (now key " + b + ")"
		if r.key != "" {
			changed = fmt.Sprintf(" If it was started without --encrypt-manifest, and %s pointed at %s then, "+
				"point it back at that key while it resumes here.", named, stored)
		}
	}
	return &runMismatch{under: under, changed: changed}, nil
}

// elsewhere reports whether a and b are KMS ARNs of other partitions,
// regions or accounts. An alias names a key in its own, so then they name
// no one key.
func elsewhere(a, b string) bool {
	pa, oka := kmsARNPlace(a)
	pb, okb := kmsARNPlace(b)
	return oka && okb && pa != pb
}

// kmsARNPlace returns where KMS ARN s is, its partition, region and
// account; ok is false when s isn't a KMS ARN.
func kmsARNPlace(s string) (place string, ok bool) {
	parts := strings.SplitN(s, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "kms" {
		return "", false
	}
	return parts[1] + ":" + parts[3] + ":" + parts[4], true
}

// resolve returns the key name names: itself when it names one key
// (encryption.NamesOneKey), and for an alias the ARN of the key it points
// at now, resolved once (resolveKeyName).
func (r *runStore) resolve(ctx context.Context, name string) (string, error) {
	if encryption.NamesOneKey(name) {
		return name, nil
	}
	if res, ok := r.resolved[name]; ok {
		return res.arn, res.err
	}
	arn, err := resolveKeyName(ctx, r.keys, name, r.id)
	if r.resolved == nil {
		r.resolved = map[string]resolution{}
	}
	r.resolved[name] = resolution{arn: arn, err: err}
	return arn, err
}

// resolveKeyName returns the ARN of the key alias name points at now, as
// KMS DescribeKey reports it, or, for a role that may not describe the key,
// as KMS reports it for a data key generated under the alias for upload id
// (encryption.ResolveKey). The AWS managed key takes no data key but S3's,
// so it resolves by DescribeKey alone.
func resolveKeyName(ctx context.Context, keys keyResolverAPI, name, id string) (string, error) {
	if keys == nil {
		return "", fmt.Errorf("resolve KMS key %s, which takes kms:DescribeKey on it: no KMS client", name)
	}
	out, err := keys.DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: aws.String(name)})
	if err == nil {
		if out.KeyMetadata != nil && encryption.NamesOneKey(aws.ToString(out.KeyMetadata.Arn)) {
			return aws.ToString(out.KeyMetadata.Arn), nil
		}
		err = errors.New("KMS reported no key ARN")
	}
	if arn, gerr := encryption.ResolveKey(ctx, keys, name, encryption.ManifestIdentity{UploadID: id}); gerr == nil {
		return arn, nil
	}
	return "", fmt.Errorf("resolve KMS key %s, which takes kms:DescribeKey on it: %w", name, err)
}

// uploadListing is the S3 client `create upload --resume` lists an upload's
// objects through (#2403 review round 2). A first page it was sent for, of
// a request with no continuation token or start key, is answered again with
// the first answer, so the listings for the upload's transfer mode (#1856)
// list it once. The class check (#1896, listedClasses) and the key check
// (refuseKeyOnlyTheObjectsShow) share one pass over every page
// (listedUpload), which keeps what they need of it: the classes its data
// objects are in, and the oldest keyCheckSample of each kind.
//
// #2403 review round 4: it kept every page it was answered, about 400 B an
// object, held until the resume started: 400 MB for a million. A request
// that failed isn't kept. It is used from one goroutine.
type uploadListing struct {
	storedKeyAPI
	answers map[listRequest]*s3.ListObjectsV2Output // first pages
	scans   map[string]*uploadScan                  // by bucket and upload root
}

// listRequest is what a first-page ListObjectsV2 request asks of
// uploadListing.
type listRequest struct {
	bucket, prefix, delimiter string
	encoding                  types.EncodingType
	maxKeys                   int32
}

// ListObjectsV2 lists as in: a first page once.
func (l *uploadListing) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input,
	opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if aws.ToString(in.ContinuationToken) != "" || aws.ToString(in.StartAfter) != "" {
		return l.storedKeyAPI.ListObjectsV2(ctx, in, opts...)
	}
	req := listRequest{bucket: aws.ToString(in.Bucket), prefix: aws.ToString(in.Prefix),
		delimiter: aws.ToString(in.Delimiter), encoding: in.EncodingType, maxKeys: aws.ToInt32(in.MaxKeys)}
	if out, ok := l.answers[req]; ok {
		return out, nil
	}
	out, err := l.storedKeyAPI.ListObjectsV2(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	if l.answers == nil {
		l.answers = map[listRequest]*s3.ListObjectsV2Output{}
	}
	l.answers[req] = out
	return out, nil
}

// uploadScan is what one pass over an upload's listing found of its data
// objects, chunks (shard-N/) and direct objects (files/): the storage
// classes they are in, and the oldest keyCheckSample of each kind, oldest
// first (keepOldest), their keys decoded.
type uploadScan struct {
	classes       map[string]bool
	chunks, files []types.Object
}

// listedUpload returns what a pass over the listing of upload id under
// bucket/prefix finds, once for client, when it is an uploadListing. The
// keys are asked for URL-encoded (EncodingType url), as listStoredSizes
// asks for them, and decoded: a key can hold a character XML 1.0 can't
// carry, as U+0001 in a file's name, and the SDK's XML decoder refuses the
// whole page, so one such file refused every resume of its upload here
// (#2403 review round 4). A key that doesn't decode is passed over, as
// listStoredSizes passes it over.
func listedUpload(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix, id string) (*uploadScan, error) {
	base := manifest.UploadKey(prefix, id, "")
	l, cached := client.(*uploadListing)
	if cached {
		if sc, ok := l.scans[bucket+"\x00"+base]; ok {
			return sc, nil
		}
		client = l.storedKeyAPI // its pages aren't kept
	}
	sc := &uploadScan{classes: map[string]bool{}}
	pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
		Prefix: aws.String(base), EncodingType: types.EncodingTypeUrl})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			if isAccessDenied(err) {
				return nil, fmt.Errorf("list s3://%s/%s, which takes s3:ListBucket: %w", bucket, base, err)
			}
			return nil, fmt.Errorf("list s3://%s/%s: %w", bucket, base, err)
		}
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			if page.EncodingType == types.EncodingTypeUrl {
				if key, err = url.QueryUnescape(key); err != nil {
					continue
				}
			}
			o.Key = aws.String(key)
			switch rel := strings.TrimPrefix(key, base); {
			case strings.HasPrefix(rel, "shard-"):
				sc.chunks = keepOldest(sc.chunks, o)
			case strings.HasPrefix(rel, "files/"):
				sc.files = keepOldest(sc.files, o)
			default:
				continue // its manifests
			}
			class := string(o.StorageClass)
			if class == "" {
				class = string(types.StorageClassStandard)
			}
			sc.classes[class] = true
		}
	}
	if cached {
		if l.scans == nil {
			l.scans = map[string]*uploadScan{}
		}
		l.scans[bucket+"\x00"+base] = sc
	}
	return sc, nil
}

// storedDataKeys reads the encryption of up to keyCheckSample of the data
// objects upload id under bucket/prefix stored (listedUpload): its oldest
// chunks (shard-N/), then its oldest direct objects (files/), each oldest
// first, and at least half the sample of each kind where it stored as many.
// An object stored since the upload's own, as one planted beside them, is
// read after its kind's, wherever its key sorts, and not at all behind as
// many older ones, so newer objects of one kind can't keep the other's from
// being read (#2403 review round 3). err is set when the upload can't be
// listed; an object that can't be read has its own.
func storedDataKeys(ctx context.Context, client storedKeyAPI, bucket, prefix, id string) ([]storedObject, error) {
	sc, err := listedUpload(ctx, client, bucket, prefix, id)
	if err != nil {
		return nil, err
	}
	nc := min(len(sc.chunks), keyCheckSample-min(len(sc.files), keyCheckSample/2))
	sample := slices.Concat(sc.chunks[:nc], sc.files[:min(len(sc.files), keyCheckSample-nc)])
	objects := make([]storedObject, 0, len(sample))
	for _, o := range sample {
		key := aws.ToString(o.Key)
		h, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		switch {
		case err != nil && isAccessDenied(err):
			err = fmt.Errorf("read the encryption of s3://%s/%s with a HEAD, which takes s3:GetObject: %w", bucket, key, err)
			objects = append(objects, storedObject{key: key, err: err})
		case err != nil:
			err = fmt.Errorf("read the encryption of s3://%s/%s with a HEAD: %w", bucket, key, err)
			objects = append(objects, storedObject{key: key, err: err})
		case !isKMSEncryption(h.ServerSideEncryption):
			objects = append(objects, storedObject{key: key})
		case aws.ToString(h.SSEKMSKeyId) == "":
			objects = append(objects, storedObject{key: key, kmsKey: awsManagedS3Key})
		default:
			objects = append(objects, storedObject{key: key, kmsKey: aws.ToString(h.SSEKMSKeyId)})
		}
	}
	return objects, nil
}

// keepOldest adds o to oldest, the keyCheckSample oldest objects found so
// far, oldest first, if it is older than one of them.
func keepOldest(oldest []types.Object, o types.Object) []types.Object {
	i := sort.Search(len(oldest), func(i int) bool { return olderObject(o, oldest[i]) })
	if i == keyCheckSample {
		return oldest
	}
	oldest = slices.Insert(oldest, i, o)
	return oldest[:min(len(oldest), keyCheckSample)]
}

// olderObject reports whether S3 lists a as stored before b, or, stored
// in the same second, a's key as sorting first.
func olderObject(a, b types.Object) bool {
	ta, tb := aws.ToTime(a.LastModified), aws.ToTime(b.LastModified)
	if !ta.Equal(tb) {
		return ta.Before(tb)
	}
	return aws.ToString(a.Key) < aws.ToString(b.Key)
}

// bucketDefaultKey returns the KMS key an object stored in bucket naming no
// encryption is stored under, its default encryption's, "" for none, and a
// description of that encryption. err is set when the default can't be
// read; a store that reports none, ServerSideEncryptionConfigurationNotFound
// or NotImplemented, has none (#2403 review round 3).
func bucketDefaultKey(ctx context.Context, client storedKeyAPI, bucket string) (kmsKey, desc string, err error) {
	out, err := client.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: aws.String(bucket)})
	if err != nil {
		var ae smithy.APIError
		if errors.As(err, &ae) && (ae.ErrorCode() == "ServerSideEncryptionConfigurationNotFoundError" ||
			ae.ErrorCode() == "NotImplemented") {
			return "", "none", nil
		}
		return "", "", fmt.Errorf("read the default encryption of bucket %s, which takes "+
			"s3:GetEncryptionConfiguration: %w", bucket, err)
	}
	if c := out.ServerSideEncryptionConfiguration; c != nil {
		for _, r := range c.Rules {
			d := r.ApplyServerSideEncryptionByDefault
			switch {
			case d == nil:
				continue
			case !isKMSEncryption(d.SSEAlgorithm):
				return "", sseName(d.SSEAlgorithm), nil
			case aws.ToString(d.KMSMasterKeyID) == "":
				return awsManagedS3Key, "SSE-KMS under the AWS managed key " + awsManagedS3Key, nil
			}
			return aws.ToString(d.KMSMasterKeyID), "SSE-KMS under " + aws.ToString(d.KMSMasterKeyID), nil
		}
	}
	return "", "SSE-S3", nil
}

// sseName is how a refusal names S3 encryption algorithm a.
func sseName(a types.ServerSideEncryption) string {
	if a == types.ServerSideEncryptionAes256 {
		return "SSE-S3"
	}
	return string(a)
}

// isKMSEncryption reports whether S3 encryption algorithm a is SSE-KMS.
func isKMSEncryption(a types.ServerSideEncryption) bool {
	return a == types.ServerSideEncryptionAwsKms || a == types.ServerSideEncryptionAwsKmsDsse
}

// partialReader reads the plaintext partial manifest of upload uploadID.
type partialReader func(ctx context.Context, uploadID string) (*manifest.Manifest, error)

// autoDetectResumeUploadID returns the newest interrupted upload of source to
// bucket/prefix that `create upload --resume` can continue (Issue #157).
//
// #1435: it took the newest partial manifest under the prefix, of any source,
// from the first 1,000 keys only, and passed over encrypted ones, so a resume
// could finish another directory's upload with this one's files. Every page is
// now listed, and an upload is chosen only if its partial manifest records this
// source, bucket and prefix and it has no final manifest. An encrypted partial
// manifest can't be read without its KMS key, which create upload doesn't take,
// so such an upload is never chosen, but it is named: on warn when a plaintext
// upload is resumed instead, and in the error when none is.
//
// #1977 review round 2 (Low 2): local is the local resume state of source to
// bucket/prefix (resume.DetectInterruptedUpload), nil when none is saved, and
// its upload is a candidate too, as of when the state was last saved. A run
// stopped before it recorded its first chunk saves that state alone, with no
// partial manifest, so the "run the same command with --resume" its error
// gave found nothing to resume.
func autoDetectResumeUploadID(ctx context.Context, lister s3.ListObjectsV2APIClient, read partialReader,
	bucket, prefix, source string, local *resume.UploadState, warn io.Writer) (string, error) {
	type partial struct {
		id        string
		modified  time.Time
		encrypted bool
		local     bool // the local state's upload, which has no partial manifest
	}
	partials := map[string]*partial{}
	completed := map[string]bool{}
	for _, listPrefix := range manifest.UploadsPrefixes(prefix) {
		pager := s3list.NewListObjectsV2Paginator(lister, &s3.ListObjectsV2Input{
			Bucket: aws.String(bucket), Prefix: aws.String(listPrefix),
		})
		for pager.HasMorePages() {
			page, err := pager.NextPage(ctx)
			if err != nil {
				return "", fmt.Errorf("list s3://%s/%s: %w", bucket, listPrefix, err)
			}
			for _, obj := range page.Contents {
				id, name, ok := manifest.UploadIDFromKey(listPrefix, aws.ToString(obj.Key))
				if !ok {
					continue
				}
				switch name {
				case manifest.PartialManifestFileNameGZ, manifest.PartialEncryptedManifestFileNameGZ:
					p := partials[id]
					if p == nil {
						p = &partial{id: id}
						partials[id] = p
					}
					if t := aws.ToTime(obj.LastModified); t.After(p.modified) {
						p.modified = t
					}
					p.encrypted = p.encrypted || name == manifest.PartialEncryptedManifestFileNameGZ
				case manifest.ManifestFileNameGZ, manifest.ManifestFileName,
					manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName:
					completed[id] = true
				}
			}
		}
	}

	candidates := make([]*partial, 0, len(partials)+1)
	for id, p := range partials {
		if !completed[id] {
			candidates = append(candidates, p)
		}
	}
	if l := local; l != nil && !l.IsComplete() && !completed[l.UploadID] && partials[l.UploadID] == nil &&
		filepath.Clean(l.SourceDir) == filepath.Clean(source) && l.Bucket == bucket && l.Prefix == prefix {
		modified := l.LastSave
		if modified.IsZero() {
			modified = l.StartTime
		}
		candidates = append(candidates, &partial{id: l.UploadID, modified: modified, encrypted: l.EncryptManifest, local: true})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].modified.Equal(candidates[j].modified) {
			return candidates[i].modified.After(candidates[j].modified)
		}
		return candidates[i].id > candidates[j].id
	})

	var encrypted []string
	others := 0
	for _, c := range candidates {
		if c.encrypted {
			encrypted = append(encrypted, c.id)
			continue
		}
		if !c.local {
			m, err := read(ctx, c.id)
			if err != nil {
				return "", fmt.Errorf("read the partial manifest of upload %s (pass --upload-id to choose the upload): %w", c.id, err)
			}
			if pipeline.ResumeTargetMismatch(m, source, bucket, prefix) != nil {
				others++
				continue
			}
		}
		if len(encrypted) > 0 {
			_, _ = fmt.Fprintf(warn, "⚠️  Newer interrupted upload(s) with an encrypted manifest (--encrypt-manifest) were not considered: %s. "+
				"create upload can't read their source or resume them; `cargoship resume ID` can.\n", strings.Join(encrypted, ", "))
		}
		return c.id, nil
	}

	msg := fmt.Sprintf("no interrupted upload of %s found under s3://%s/%s", source, bucket, manifest.UploadsPrefix(prefix))
	if others > 0 {
		msg += fmt.Sprintf("; skipped %d of other sources or destinations", others)
	}
	if len(encrypted) > 0 {
		msg += fmt.Sprintf("; %d with an encrypted manifest (--encrypt-manifest), %s, can't be checked or resumed by create upload "+
			"(resume one with `cargoship resume ID`)", len(encrypted), strings.Join(encrypted, ", "))
	}
	return "", errors.New(msg)
}
