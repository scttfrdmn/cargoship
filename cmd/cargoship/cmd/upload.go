package cmd

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/observability/bindguard"
	"github.com/scttfrdmn/cargoship/pkg/observability/metrics"
	"github.com/scttfrdmn/cargoship/pkg/observability/tracing"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// NewUploadCmd creates the 'upload' command: a sharded, chunked upload (Issue #95)
func NewUploadCmd() *cobra.Command {
	var (
		region           string
		storageClass     string
		shardCount       int
		shardStrategy    string
		compressionLevel int
		frameSize        string // #436: --frame-size, parsed to bytes (e.g. "16MiB", "0")
		quiet            bool

		// v0.6.2: Advanced transporter configuration
		transporterType    string
		enableOptimization bool
		congestionControl  string

		// Issue #155: Observability configuration
		enableTracing     bool
		tracingExporter   string
		tracingEndpoint   string
		tracingSampleRate float64
		prometheusAddr    string

		// Issue #163: Encryption configuration
		kmsKeyID        string
		encryptManifest bool

		// Issue #520: Writer isolation (fleet)
		writerID string

		// Issue #119: Resume configuration
		forceRestart bool
		resumeFlag   bool

		// Issue #168: Skip confirmation prompts
		skipConfirmation bool

		// Issue #179: Incremental sync
		incrementalMode bool
		prevManifest    string
		trustPlaintext  bool         // #1652: --trust-plaintext-manifest, for the chain --incremental builds on
		trustKeys       manifestKeys // #2363: --trust-manifest-key, for an encrypted version of it
		allowMixedRoots bool         // #1713: --allow-mixed-roots, a version of another root than --prev-manifest's
		// maxDeletePercent is --max-delete-percent, the share of the dataset's
		// files a full version --incremental stores in place of a chain with
		// a version held rooted may leave out (#2483 review, I1; sync's #1639).
		maxDeletePercent int

		// Issue #180: DVC .dvc file generation
		generateDVCFiles bool
		dvcOutputDir     string

		// Issue #183: DVC budget integration
		dvcProject   string
		uploadTags   []string // "key=value" pairs
		ignoreBudget bool     // #629: skip the pre-write cap gate

		// Issue #185: DVC pipeline metadata extraction
		dvcStage           string
		includeGitMetadata bool

		// v0.13.0: DVC stage auto-discovery
		dvcAuto bool

		// #1279: --json prints jsonRes on stdout at the end.
		jsonOut bool
		jsonRes uploadResult
	)

	cmd := &cobra.Command{
		Use:   "upload SOURCE_DIR DESTINATION",
		Short: "Upload a directory to S3 as compressed chunks spread over shards",
		Long: `Upload a directory to S3 as compressed chunks spread over shards (S3 prefixes).

Each upload divides the dataset's chunks among multiple shards for parallel
uploads, providing:
- Intelligent shard distribution (round-robin, hash, size, type, or directory)
- Content-aware zstd compression, with an optional fixed-level override
- Parallel uploads for maximum throughput
- Automatic manifest generation for easy restore
- Progress tracking

Only regular files are stored. A source path that is a symbolic link to a
directory is followed, as find -H does; links inside the tree are skipped.

Shard Count:
  CargoShip automatically selects between 4 and 32 shards when --shard-count is
  0 (the default). If automatic selection fails, it falls back to 8.

Shard Strategies:
  round-robin - Distribute by chunk order (even shards, cheapest; default)
  hash        - Hash of chunk contents (stable across runs)
  size        - Least-loaded shard by bytes (evens out uneven chunk sizes)
  type        - Group chunks by predominant content type
  directory   - Group chunks by common directory prefix

Compression:
  By default CargoShip picks a zstd level per chunk from the content it
  contains — level 1 for already-compressed data, up to level 9 for source
  code. Passing --compression-level overrides that and pins every chunk to one
  level. Note that zstd has only four internal levels, so values map in bands
  (1-2 fastest, 3-5 default, 6-8 better, 9-22 best); the effective setting is
  reported at upload start.

Examples:
  # Upload with defaults (auto shard count, round-robin, content-aware compression)
  cargoship upload /data s3://my-bucket/dataset

  # Upload with custom shard count and strategy
  cargoship upload /data s3://my-bucket/dataset --shard-count 20 --shard-strategy size

  # Pin every chunk to zstd's best tier (disables content-aware selection;
  # any level from 9 to 22 is the same tier)
  cargoship upload /data s3://my-bucket/dataset --compression-level 9

  # Quiet mode (no progress display)
  cargoship upload /data s3://my-bucket/dataset --quiet

  # Machine-readable result: one JSON object on stdout, progress on stderr
  cargoship upload /data s3://my-bucket/dataset --json | jq -r .upload_id
` + uploadJSONHelp,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			// Parse arguments
			sourceDir := args[0]
			destination := args[1]

			// #1359: a source path that is a symbolic link to a directory is
			// followed, as `find -H` does; the links inside the tree are still
			// skipped. A link that doesn't resolve to a directory is refused,
			// naming where it points.
			root, err := manifest.ResolveSourceRoot(sourceDir)
			if err != nil {
				return err
			}

			// Validate source directory exists. As given, so an empty path
			// fails rather than becoming the working directory.
			info, err := os.Stat(sourceDir)
			if err != nil {
				return fmt.Errorf("source directory %s: %w", sourceDir, err)
			}
			if !info.IsDir() {
				return fmt.Errorf("source path %s is not a directory", sourceDir)
			}

			// Parse destination (s3://bucket/prefix format)
			bucket, prefix, err := parseS3Destination(destination)
			if err != nil {
				return fmt.Errorf("%w: invalid destination: %w", ErrUsage, err) // #1309
			}
			// #2095 item 4: before the writer id folds into it, which
			// path.Join-ed x/.. into the bucket root's writers/<id>/.
			if err := rootDetourPrefix("DESTINATION", destination, prefix, "s3://"+bucket); err != nil {
				return err
			}

			// #520 writer isolation: resolve the writer id (flag > CARGOSHIP_WRITER_ID
			// env; "auto" derives an opaque per-host id) and, when set, fold a
			// writers/<id>/ segment into the prefix so a fleet sharing one bucket never
			// collides. Empty writer id keeps today's exact layout. Fold once here so
			// every downstream use of prefix (access preflight, resume, config, the
			// printed paths) is writer-scoped.
			resolvedWriterID, err := pipeline.ResolveWriterID(writerID, cmd.Flags().Changed("writer-id"))
			if err != nil {
				return fmt.Errorf("%w: invalid --writer-id: %w", ErrUsage, err) // #1331
			}
			if resolvedWriterID != "" {
				// #2107 review: WriterPrefix path.Join-s, which made
				// s3://b/x/../y y/writers/<id>/.
				if err := writerBasePrefix(destination, bucket, prefix, resolvedWriterID); err != nil {
					return err
				}
			}
			prefix = pipeline.WriterPrefix(prefix, resolvedWriterID)

			// Validate shard strategy (#316: the pipeline owns the valid set)
			if err := validateShardStrategy(&shardStrategy); err != nil { // #1348: exit 2
				return err
			}

			// Validate compression level: 0 is content-aware, 1-22 is zstd's range.
			if err := validateCompressionLevel(compressionLevel); err != nil {
				return err
			}

			// #436: parse --frame-size (accepts "16MiB", "64MB", "0", ...).
			// 0 disables the random-access frame index (single frame per chunk).
			frameSizeBytes, err := humanize.ParseBytes(frameSize)
			if err != nil {
				return fmt.Errorf("%w: invalid --frame-size %q: %w", ErrUsage, frameSize, err) // #1331
			}
			// #1440: the pipeline takes an int64, and 8 EiB or more wrapped
			// negative, which turned framing off without a word.
			if frameSizeBytes > math.MaxInt64 {
				return fmt.Errorf("%w: --frame-size %q is over the largest frame size, %d bytes (8 EiB less one byte)",
					ErrUsage, frameSize, int64(math.MaxInt64))
			}
			if err := validateFrameSize(frameSize, frameSizeBytes); err != nil { // #1627: and the smallest
				return err
			}

			// Validate shard count: 0 = auto (4-32), 1-32 = manual. #1044: the
			// message said 4-32 while 1-3 were accepted, and a bad value exited 1.
			if shardCount < 0 || shardCount > 32 {
				return fmt.Errorf("%w: --shard-count must be 0 (automatic) or 1-32, got %d", ErrUsage, shardCount)
			}

			// #1044: --bucket is deprecated, since DESTINATION names the bucket; one
			// that disagrees with it was silently ignored.
			if flagBucket, _ := cmd.Flags().GetString("bucket"); flagBucket != "" && flagBucket != bucket {
				return fmt.Errorf("%w: --bucket %q disagrees with the destination's bucket %q; give the bucket in DESTINATION only",
					ErrUsage, flagBucket, bucket)
			}

			// #1044: staging and adaptive never staged anything: their transporters
			// uploaded through the embedded basic one. They are deprecated aliases.
			switch transporterType {
			case string(pipeline.TransporterStaging), string(pipeline.TransporterAdaptive):
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  --transporter %s is deprecated: it uploads exactly like basic, which is used instead\n",
					transporterType)
				transporterType = string(pipeline.TransporterBasic)
			case "", "none", string(pipeline.TransporterBasic), string(pipeline.TransporterOptimized):
			default:
				// #1463: refused after the bucket was reached, and exited 1.
				return fmt.Errorf("%w: invalid --transporter %q (must be basic, optimized or none)", ErrUsage, transporterType)
			}
			// #1463: the observability flags are checked before any AWS call;
			// they were checked once the bucket had been reached, and exited 1.
			// #2316: the tracing ones are read only with --tracing, so without
			// it they were taken and dropped without a word.
			if !enableTracing {
				if err := flagsApplyOnly(cmd, "with --tracing", "tracing-exporter", "tracing-endpoint",
					"tracing-sample-rate"); err != nil {
					return err
				}
			}
			if err := validateTracingFlags(enableTracing, tracingExporter, tracingEndpoint); err != nil {
				return err
			}
			if err := validateUploadNumbers(cmd); err != nil { // #1651
				return err
			}
			allowPublic, _ := cmd.Flags().GetBool("allow-public-observability")
			if err := bindguard.Guard("Prometheus metrics", prometheusAddr, allowPublic); err != nil {
				return fmt.Errorf("%w: %w", ErrUsage, err)
			}
			if failOn, _ := cmd.Flags().GetString("fail-on"); failOn != "" {
				if _, _, err := accessFailOnThreshold(failOn); err != nil {
					return err
				}
			}

			// #2894: --force-restart skips the resume detection, so --resume
			// beside it was dropped: a new upload started, and the interrupted
			// one's chunks and state stayed, billed, without a word. Their
			// values, not Changed(): an explicit =false asks for nothing (#2708).
			if forceRestart && resumeFlag {
				return fmt.Errorf("%w: --force-restart and --resume ask for opposite things: --force-restart starts a new upload "+
					"and leaves an interrupted one as it is, and --resume continues the interrupted one; give one", ErrUsage)
			}

			// #1002: --incremental without a predecessor ran a full upload
			// labelled incremental, with no parent to chain to.
			if incrementalMode && prevManifest == "" {
				return fmt.Errorf("%w: --incremental requires --prev-manifest (the manifest of the upload to compare against)", ErrUsage)
			}
			if prevManifest != "" && !incrementalMode {
				return fmt.Errorf("%w: --prev-manifest is only used with --incremental", ErrUsage)
			}
			if !incrementalMode {
				// #2708: an explicit =false asks for nothing (askingFlags).
				if err := flagsApplyOnly(cmd, "with --incremental", askingFlags(cmd, "trust-plaintext-manifest", // #1652
					"trust-manifest-key", "allow-mixed-roots", "max-delete-percent")...); err != nil { // #2363, #1713, #2483 review I1
					return err
				}
			}
			if maxDeletePercent < 1 || maxDeletePercent > 100 { // #2483 review, I1: as sync's
				return fmt.Errorf("%w: --max-delete-percent must be 1-100, got %d", ErrUsage, maxDeletePercent)
			}

			// #989: the config file's storage.default_storage_class and
			// storage.kms_key_id are the flags' defaults, and
			// security.require_encryption refuses an upload without a key.
			settings := userSettings()
			classSettings := settings // #1565: a bad class from the file names the key, not the flag
			if autoTier, _ := cmd.Flags().GetBool("auto-tier"); autoTier {
				classSettings = nil // --auto-tier picks the classes; the file's default isn't used
			}
			if storageClass, err = writerStorageClass(cmd, storageClass, classSettings); err != nil { // #1463
				return err
			}
			if !cmd.Flags().Changed("kms-key-id") && settings.KMSKeyID != "" {
				kmsKeyID = settings.KMSKeyID
			}
			// #1624 review round 3: a resume stores the rest under the key the
			// upload started with, so it is checked against that key once the
			// resume is decided, below. It was checked against the flags here,
			// so an upload started with a key and resumed without the flag was
			// refused. Checked here, before any request, when there is nothing
			// to resume, or a key to check already.
			//
			// #1936 review: this is the run's first look at its local resume
			// states, so a state file that can't be read is warned of here,
			// once, before a refusal that ends the run. The later look, which
			// settles the resume, says nothing more of it.
			interrupted := false
			if !forceRestart {
				var skipped []resume.SkippedState
				interrupted, skipped = interruptedUploadOf(root.Resolved, bucket, prefix)
				warnSkippedStates(cmd.ErrOrStderr(), skipped)
			}
			if forceRestart || kmsKeyID != "" || !interrupted {
				if err := requireEncryption(settings, kmsKeyID, "upload"); err != nil {
					return err
				}
			}

			// Validate encryption flags (Issue #163)
			if encryptManifest && kmsKeyID == "" {
				return fmt.Errorf("%w: --encrypt-manifest requires --kms-key-id to be set", ErrUsage) // #1309
			}
			// #1037: direct mode names every object after its file, which is what
			// --encrypt-manifest exists to hide.
			// #1044: the flags' values, not Changed(): --direct-upload=false is "no".
			directUpload, _ := cmd.Flags().GetBool("direct-upload")
			forceDirectUpload, _ := cmd.Flags().GetBool("force-direct-upload")
			if encryptManifest && (directUpload || forceDirectUpload) {
				return fmt.Errorf("%w: --encrypt-manifest can't be combined with --direct-upload or --force-direct-upload: "+
					"direct mode stores each file as an object named by its path, which would expose the names the manifest encryption hides", ErrUsage)
			}
			// #1243: --direct-upload is tri-state. Unset is automatic, true forces
			// direct mode, and an explicit false packs every file into chunks. False
			// used to mean only "not forced", and automatic direct mode stayed on.
			noDirectUpload := cmd.Flags().Changed("direct-upload") && !directUpload
			if noDirectUpload && forceDirectUpload {
				return fmt.Errorf("%w: --direct-upload=false and --force-direct-upload contradict each other", ErrUsage)
			}
			// #1461: these shape chunks, and direct mode makes none, so automatic
			// direct mode dropped them without a word. Setting one now packs the
			// tree into chunks; forcing direct mode as well is a contradiction.
			// #1798 review round 1: --compression-level 0 is the default, so it
			// isn't one.
			chunkFlags := chunkFlagsSet(cmd)
			if len(chunkFlags) > 0 && (directUpload || forceDirectUpload) {
				return fmt.Errorf("%w: %s %s chunks, and --direct-upload and --force-direct-upload store each file as its own object, in no chunk",
					ErrUsage, strings.Join(chunkFlags, ", "), shapesVerb(chunkFlags))
			}
			// #1243: 0 turns automatic direct mode off, since no tree fits under a
			// 0 MB limit; it used to be replaced by the 500 MB default.
			directThresholdMB, _ := cmd.Flags().GetInt("direct-upload-threshold-mb")
			if directThresholdMB < 0 {
				return fmt.Errorf("%w: --direct-upload-threshold-mb must be 0 (no automatic direct upload) or more, got %d",
					ErrUsage, directThresholdMB)
			}
			if err := directTuningRefusal(cmd, directTuning{directUpload: directUpload, forceDirect: forceDirectUpload,
				noDirect: noDirectUpload, encryptManifest: encryptManifest, incremental: incrementalMode,
				resume: resumeFlag || interrupted, chunkFlags: chunkFlags}); err != nil { // #2895, #3027
				return err
			}

			// Validate auto-tier flag (Issue #32)
			autoTier, _ := cmd.Flags().GetBool("auto-tier")
			if autoTier && cmd.Flags().Changed("storage-class") {
				return fmt.Errorf("%w: cannot use both --auto-tier and --storage-class (they are mutually exclusive)", ErrUsage)
			}
			// #1348: the tiering and --tag flags are checked here, before any AWS
			// call, so a mistake in them is a usage error. They used to be checked
			// after the bucket was reached, and exited 1.
			tierMaxStr, _ := cmd.Flags().GetString("tier-max")
			tierMax, err := parseTierMax(tierMaxStr)
			if err != nil {
				return err
			}
			hotDays, _ := cmd.Flags().GetInt("tier-hot-days")
			coldDays, _ := cmd.Flags().GetInt("tier-cold-days")
			archiveDays, _ := cmd.Flags().GetInt("tier-archive-days")
			tierStrategy, _ := cmd.Flags().GetString("tier-strategy") // Issue #164
			if tierStrategy != "youngest-file" && tierStrategy != "tier-aware" {
				return fmt.Errorf("%w: invalid --tier-strategy %q (must be 'youngest-file' or 'tier-aware')", ErrUsage, tierStrategy)
			}
			if tierStrategy == "tier-aware" && !autoTier {
				return fmt.Errorf("%w: --tier-strategy=tier-aware requires --auto-tier to be enabled", ErrUsage)
			}
			// #1464: these only shape --auto-tier and --check-access, and were
			// accepted and dropped without them.
			if !autoTier {
				if err := flagsApplyOnly(cmd, "with --auto-tier", "tier-max", "tier-hot-days", "tier-cold-days", "tier-archive-days"); err != nil {
					return err
				}
			} else if err := validateTierDays(cmd); err != nil { // #1651
				return err
			}
			if checkAccess, _ := cmd.Flags().GetBool("check-access"); !checkAccess {
				if err := flagsApplyOnly(cmd, "with --check-access", "fail-on"); err != nil {
					return err
				}
			}
			// #2213: --dvc-output-dir is where --generate-dvc-files writes
			// the .dvc files; without it, the directory was ignored.
			if !generateDVCFiles {
				if err := flagsApplyOnly(cmd, "with --generate-dvc-files", "dvc-output-dir"); err != nil {
					return err
				}
			}
			uploadTagMap, err := parseUploadTags(uploadTags) // Issue #183
			if err != nil {
				return err
			}
			// #2217: a budget in the config file refuses the upload (#1694)
			// before it says anything. The refusal came at the gate, after
			// the upload's whole configuration and shard analysis were
			// printed, as if it were about to write. The gate keeps its own
			// check.
			// #2318 review round 4: the class only when there is nothing to
			// resume. A resume stores in the class it keeps, which is checked
			// once it is settled, below, as is a new upload started instead.
			// A resume that kept STANDARD was refused for the file's default.
			policyClass := ""
			if forceRestart || !interrupted {
				policyClass = storageClass
			}
			if err := refuseFilePolicies(userSettings(), "upload", policyClass); err != nil { // #2318: --ignore-budget too
				return err
			}
			if !ignoreBudget {
				if err := refuseFileBudgets(userSettings(), "upload"); err != nil {
					return err
				}
			}
			// #1279: --auto-tier picks a class per chunk, so there is no one class.
			jsonRes.Bucket, jsonRes.Prefix = bucket, prefix
			if !autoTier {
				jsonRes.StorageClass = storageClass
			}
			jsonRes.AutoTier = autoTier

			// #881: --congestion-control sets the kernel TCP algorithm on every
			// S3 socket (Linux). Resolve it against the host first, so an
			// explicit request that can't be honoured is reported, not ignored.
			cc, err := cargoconfig.NormalizeCongestionControl(congestionControl)
			if err != nil {
				return fmt.Errorf("%w: --congestion-control: %w", ErrUsage, err)
			}
			congestionControl = cc
			ccReport := cargoconfig.ResolveCongestionControl(cc)
			if ccReport.Warning != "" {
				_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  %s\n", ccReport.Warning)
			}
			if !quiet {
				termsafe.Printf("TCP congestion control: %s\n", ccReport)
			}

			// Create S3 client with optimized HTTP transport
			httpConfig := cargoconfig.DefaultHTTPTransportConfig()
			httpConfig.CongestionControl = ccReport.Effective
			httpConfig.OnCongestionError = func(err error) {
				_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  %v\n", err)
			}
			// #986: --region, else AWS_REGION / the profile, else the bucket's region.
			awsCfg, err := loadAWSConfig(ctx, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}
			region = awsCfg.Region
			s3Client, err := cargoconfig.GetOrCreateS3Client(ctx, bucket, region, fileProfile(settings), httpConfig)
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
			// #986: a configured region that isn't the bucket's was corrected by
			// that request; the manifest, KMS and cost records use the bucket's.
			region = cargoconfig.ClientBucketRegion(s3Client, bucket)

			// The directory read: the source itself, or the one its link points
			// to (#1359). The manifest records it as source_path, and the link
			// as source_link.
			absPath := root.Resolved

			// #316: --compression-level is an override; 0, the default since
			// #1254, keeps content-aware per-chunk selection. #2386: how the
			// upload writes its chunks, which a resume keeps.
			chunks := chunkSettings{compressionLevel: compressionLevel, shardStrategy: shardStrategy,
				frameSize: int64(frameSizeBytes)}
			if chunks.shardStrategy == "" {
				chunks.shardStrategy = pipeline.ShardStrategyRoundRobin // --shard-strategy ""
			}

			// #2313: how the upload stores its files, which a resume keeps.
			var store storeSettings
			store.tagChunks, _ = cmd.Flags().GetBool("tag-chunks")
			store.dedup, _ = cmd.Flags().GetBool("enable-dedup")
			noFileChecksums, _ := cmd.Flags().GetBool("no-file-checksums")
			store.fileChecksums = !noFileChecksums

			// Issue #119: detect an interrupted upload of this source→destination
			// and, if the user resumes, carry its UploadID so the pipeline skips
			// chunks already uploaded (resume fields applied to the config below).
			// #1439: before the shard count is chosen, which a resume keeps.
			var resumeUploadID string
			var resumeMode string           // #1282: the interrupted upload's transfer mode
			var listedMode string           // #2022: the mode its objects show, when listedResumeMode listed them
			var modeListed bool             // #2022: whether it did
			var parentMode string           // #1798 review round 2: --incremental's dataset's transfer mode
			var resumed *resume.UploadState // #1625: the state of the upload this run resumes
			var resumeChunkSizeMB int       // #1968: the fixed chunk size it was started with, 0 for adaptive
			// #1623 review: --prev-manifest is read once, for the resume's check
			// and the plan, so both see the same manifest.
			var prevLoaded *manifest.Manifest
			var parentVersion *manifest.Manifest // #1888: the version --incremental's builds on
			// fullVersion is set when --incremental stores a full version that
			// continues the dataset, in place of a chain with a version held
			// rooted (#2141, option (c)).
			var fullVersion bool
			// replaces is the --prev-manifest upload such a full version
			// continues, as an incremental of it would have (#2483 review,
			// nit 5: Manifest.ReplacesManifestID).
			var replaces string
			// notBefore is the time a read by date counts replaces from,
			// which such a full version records when it is later than its
			// own (#3053, Manifest.NotBefore).
			var notBefore time.Time
			// keepsDeleted is set when the version an incremental builds on
			// records that it doesn't track deletes (#2483 review round 2,
			// I3), as a full version in place of a chain with a version held
			// rooted does, and a sync without --track-deletes: the new version
			// records it too, so `dataset prune` keeps holding the files such
			// a full version left out (KeepsDeletedFiles) once it is kept.
			var keepsDeleted bool
			// mixedRootsNote is refuseMixedRoot's warning, printed once the
			// version is known to build on --prev-manifest (#2483 review,
			// nit 7): a full version in its place builds on nothing, so its
			// chain has one source root.
			var mixedRootsNote bytes.Buffer
			if incrementalMode {
				var lerr error
				if prevLoaded, lerr = loadPrevManifest(prevManifest); lerr != nil {
					return lerr
				}
			}
			if !forceRestart {
				// #1906: the state files it skips were warned of at the first
				// look (interruptedUploadOf). #2390 review: --resume is refused
				// on them below when no state of the upload is found.
				detectedState, skippedStates, derr := resume.DetectInterruptedUpload(absPath, bucket, prefix)
				// #1786 review round 3: the upload's final manifest, to compare
				// the source with when a resume finds the upload completed.
				completedStore := syncManifestStore{s3: s3Client, kms: newKMSClient(awsCfg, s3Client, bucket), bucket: bucket, prefix: prefix}
				// #1934: and its record, when nothing recorded it, as this run
				// records an upload (recordUploadCost).
				completedRecord := completedCost{projectID: dvcProject, storageClass: storageClass, region: region,
					location: cost.UploadLocation(bucket, prefix)}
				if dvcProject != "" {
					completedRecord.tags = uploadTagMap
				}
				superseded := false // a completed upload's state, removed for this new upload
				// #1628 review: with --resume, what a resume keeps is settled
				// before anything else. In a terminal the prompt comes first,
				// so a "no" starts a new upload whatever the flags, and a "yes"
				// the flags can't resume is refused, saying a "no" starts fresh.
				asked := resumeAsked{
					encryption: encryptionFlags{
						kmsKeyID: kmsKeyID, encryptManifest: encryptManifest,
						keySet: cmd.Flags().Changed("kms-key-id"), manifestSet: cmd.Flags().Changed("encrypt-manifest"),
						configKeyID: settings.KMSKeyID,
					},
					storageClass: storageClass, autoTier: autoTier,
					tiers: tierSettings{hotDays: hotDays, coldDays: coldDays, archiveDays: archiveDays,
						max: tierMax, strategy: tierStrategy},
					changed:      cmd.Flags().Changed,
					directUpload: directUpload, forceDirectUpload: forceDirectUpload, noDirectUpload: noDirectUpload,
					chunkFlags: chunkFlags, shardCount: shardCount, project: dvcProject, tags: uploadTagMap,
					incremental: incrementalMode, prev: prevLoaded, store: store, chunks: chunks,
				}
				if derr != nil && resumeFlag {
					// #2385: --resume asked to resume, and a new upload sent every
					// file again under a new ID, with the stopped one's objects
					// left billed.
					return resumeDetectError(absPath, bucket, prefix, derr)
				} else if derr != nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  Warning: Failed to check for interrupted uploads: %v\n", derr)
				} else if resumeFlag && mayHideTheUpload(detectedState, skippedStates) {
					// #2390 review: and so when a state file was skipped which
					// may be the upload's.
					return resumeSkippedError(absPath, bucket, prefix, detectedState, skippedStates)
				} else if resumeFlag && detectedState != nil && detectedState.IsComplete() {
					// #1786 review round 2: the upload --resume would resume, by
					// a state marked completed, as a resume that found its
					// manifest marks it. A second --resume started a new upload
					// of the source; it finds the upload complete, as the first
					// did, while its manifest is stored. A state whose manifest
					// is gone is no upload to resume. Round 3: one whose
					// manifest can't be checked fails, as the resume of a state
					// not marked does; it started a second upload of the source,
					// under a new ID. And the upload is done only while the
					// source is unchanged since (settleCompleted). Round 4: and
					// while this run asks for the encryption it was uploaded
					// with, and round 5, its storage class and --tier-*
					// settings (completedKept).
					cerr := refuseCompletedResume(ctx, s3Client, detectedState)
					var done *pipeline.CompletedUploadError
					switch {
					case errors.As(cerr, &done):
						holds := uploadCompletedHolds(settings, done, detectedState, asked, prefix, absPath, false)
						holds.record = recordCompletedBounded(ctx, cmd.ErrOrStderr(), done, completedRecord) // #2992
						nothing, serr := settleCompleted(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), completedStore, done, detectedState, absPath,
							holds)
						if serr != nil {
							return serr
						}
						if nothing {
							_, _ = fmt.Fprintf(cmd.OutOrStdout(), "   To upload %s again, as a new upload, run the command "+
								"without --resume.\n", absPath)
							// #1957 review round 4: #1044's warning, as a run
							// that uploads gives it, for the record made here.
							warnTagsWithoutProject(cmd.ErrOrStderr(), uploadTags, recordedProject(detectedState, dvcProject))
							jsonRes.setCompleted(done)
							return nil
						}
						superseded = true
					case cerr != nil:
						return fmt.Errorf("upload %s's local resume state is marked completed, and whether it is can't be "+
							"told: %w. Use --force-restart to start a new upload of %s", detectedState.UploadID, cerr, absPath)
					}
				} else if detectedState != nil && !detectedState.IsComplete() {
					shouldPrompt := resume.ShouldPromptForResume(detectedState)
					resumeThis := resumeFlag // explicit --resume: no prompt
					if !resumeFlag && shouldPrompt {
						resumeThis = promptForResume(detectedState)
					}
					// #1625 review round 3: a completed upload is found before
					// anything judges it as an interrupted one (resumeChecks, and
					// nothingToResume), which said to delete a complete version.
					// #1786 review round 2: and there is nothing to resume, so
					// the run succeeds. Round 3: while the source is unchanged
					// since; otherwise the run is a new upload, as with no state
					// (settleCompleted), so this comes before the checks that
					// hold the run to the upload's settings (settleResume), and
					// the new upload takes this run's flags. Round 4: but an
					// unchanged one is done only while this run asks for the
					// encryption it was uploaded with, and round 5, its storage
					// class and --tier-* settings (completedKept). Its layout
					// flags write nothing, so they don't matter.
					if resumeThis {
						if err := keepResumedState(cmd.ErrOrStderr(), detectedState); err != nil { // #1924 review rounds 3 and 4
							return err
						}
						if cerr := refuseCompletedResume(ctx, s3Client, detectedState); cerr != nil {
							var done *pipeline.CompletedUploadError
							if !errors.As(cerr, &done) {
								return cerr
							}
							holds := uploadCompletedHolds(settings, done, detectedState, asked, prefix, absPath, !resumeFlag)
							holds.record = recordCompletedBounded(ctx, cmd.ErrOrStderr(), done, completedRecord) // #2992
							nothing, serr := settleCompleted(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), completedStore, done, detectedState, absPath,
								holds)
							if serr != nil {
								return serr
							}
							if nothing {
								warnTagsWithoutProject(cmd.ErrOrStderr(), uploadTags, recordedProject(detectedState, dvcProject))
								jsonRes.setCompleted(done)
								return nil
							}
							resumeThis, superseded = false, true
						}
					}
					if resumeThis {
						kept, aerr := settleResume(settings, detectedState, asked, !resumeFlag)
						if aerr != nil {
							return aerr
						}
						// #2022: a state that records no mode, as every one
						// v0.46.0 and earlier saved, says nothing of how the
						// upload stores its files, and #1461's refusal of chunk
						// flags on a direct upload was skipped. Its partial
						// manifest says, or else its objects, as for `create
						// upload --resume` (#1856).
						if kept.mode == "" && !kept.encryptManifest {
							listedMode, modeListed, aerr = modelessResumeMode(ctx, s3Client, bucket, prefix,
								detectedState.UploadID, chunkFlags, asked.restart(), !resumeFlag)
							if aerr != nil {
								return aerr
							}
						}
						kmsKeyID, encryptManifest, storageClass = kept.kmsKeyID, kept.encryptManifest, kept.storageClass
						if !autoTier { // #2318 review round 3: the class the resume stores in, checked as above
							if err := refuseOldDefaultClass(settings, "upload", storageClass); err != nil {
								return err
							}
						}
						hotDays, coldDays, archiveDays = kept.tiers.hotDays, kept.tiers.coldDays, kept.tiers.archiveDays
						tierMax, tierStrategy = kept.tiers.max, kept.tiers.strategy
						resumeMode, shardCount, dvcProject = kept.mode, kept.shardCount, kept.project
						uploadTagMap = kept.tags // #1957 review round 3
						resumeChunkSizeMB = kept.chunkSizeMB
						store = kept.store   // #2313
						chunks = kept.chunks // #2386
						if !autoTier {
							jsonRes.StorageClass = storageClass
						}
						resumeUploadID, resumed = detectedState.UploadID, detectedState
						termsafe.Printf("🔄 Resuming upload %s — already-uploaded chunks will be skipped.\n\n", resumeUploadID)
					} else if !resumeFlag && shouldPrompt && !superseded {
						termsafe.Println("Starting fresh upload...")
					}
				}
				// #1439: with nothing to resume, --resume starts a new upload, so
				// it is safe in a retry loop (docs/reference/recovery.md). It used
				// to do that without a word. supersedeCompleted said why for a
				// completed upload's state.
				if resumeFlag && resumeUploadID == "" && derr == nil && !superseded {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "--resume: no interrupted upload of %s to s3://%s/%s to resume; "+
						"starting a new upload\n", absPath, bucket, prefix)
				}
			}
			// #1044: --tag labels the cost record --project writes, and nothing
			// else; without --project it was accepted and silently dropped. It
			// warns rather than refuses (#1191): the tags are only a label, so
			// the upload still stores everything it was asked to, and refusing
			// would fail that upload over a label. dvc-cargoship passes --tag
			// only with a project since #1181, but it is installed from a
			// checkout, so an older copy that tags every push can outlive a CLI
			// upgrade. #1957 review round 3: after the resume is settled, since
			// a resume records under the project its state records (#1896),
			// which --project needn't name.
			warnTagsWithoutProject(cmd.ErrOrStderr(), uploadTags, dvcProject)
			// #1624 review round 3: a new upload, with its own key. The check
			// above was skipped if an interrupted upload could be resumed.
			if resumeUploadID == "" {
				if err := requireEncryption(settings, kmsKeyID, "upload"); err != nil {
					return err
				}
				if !autoTier { // #2318 review round 4: and its class, as above
					if err := refuseOldDefaultClass(settings, "upload", storageClass); err != nil {
						return err
					}
				}
				// #1713. #1827: a resume checks the root under the
				// --allow-mixed-roots its upload was run with (resumeGuards).
				if incrementalMode {
					if err := refuseMixedRoot(&mixedRootsNote, prevLoaded, absPath, mixedRootsRuleOf(allowMixedRoots),
						incrementalWay{}); err != nil {
						return err
					}
				}
			}
			// #1625: what the parent check says, and keeps when it can't run, is
			// a resume's when this run resumes an upload.
			role := parentRole{}
			if resumed != nil {
				role = parentRole{resumed: resumeUploadID, cycle: cycleOf(resumed), again: "run the same command with --resume again"}
			}

			// Optional access-control posture preflight (#529): report whether
			// the target bucket is exposed before writing to it, and (with
			// --fail-on) abort if the posture is too weak. #1628 review: after the
			// resume is decided, so it checks the key the upload is resumed with.
			if checkAccess, _ := cmd.Flags().GetBool("check-access"); checkAccess {
				failOn, _ := cmd.Flags().GetString("fail-on")
				if err := runAccessPreflight(ctx, s3Client, region, "", kmsKeyID, bucket, prefix, failOn); err != nil {
					return err
				}
			}

			// Issue #106: Auto-detect optimal shard count if not specified
			var estimateAtimes pipeline.AccessTimes // #1539: its samples' access times, from before it read them
			// #1632: printed with the configuration, once it is known whether
			// the upload makes chunks to shard.
			var shardEstimate *pipeline.CalculationResult
			if shardCount == 0 {
				if !quiet {
					termsafe.Println("🔍 Analyzing workload...")
				}

				calculator := pipeline.NewAdaptiveShardCalculator()
				result, err := calculator.CalculateOptimalShardCount(ctx, absPath)
				if err != nil {
					// Non-fatal: Fall back to default
					if !quiet {
						termsafe.Printf("⚠️  Auto-detection failed (%v), using default: 8 shards\n\n", err)
					}
					shardCount = 8
				} else {
					shardCount = result.ShardCount
					estimateAtimes = result.AccessTimes
					shardEstimate = &result
				}
			}

			// v0.6.2: Create advanced transporter if requested
			var transporter interface{} // s3transport.BasicTransporter
			if transporterType != "" && transporterType != "none" {
				// Create transporter config
				transporterConfig := pipeline.TransporterConfig{
					Type:               pipeline.TransporterType(transporterType),
					S3Client:           s3Client,
					S3Config:           transporterS3Config(bucket, kmsKeyID, storageClass),
					EnableOptimization: enableOptimization,
					CongestionControl:  congestionControl,
					Logger:             nil, // Use default logger
				}

				// Create transporter
				transporter, err = pipeline.NewPipelineTransporter(transporterConfig)
				if err != nil {
					return fmt.Errorf("failed to create transporter: %w", err)
				}

				if !quiet {
					termsafe.Printf("🚀 Advanced Transporter: %s\n", transporterType)
					if enableOptimization {
						termsafe.Printf("   Optimization:      enabled (%s)\n", congestionControl)
					}
					termsafe.Printf("\n")
				}
			}

			// Issue #155: Initialize observability (tracing and metrics)
			var metricsCollector *metrics.PrometheusCollector

			// Initialize distributed tracing if enabled
			if enableTracing {
				tracingConfig := tracing.Config{
					Enabled:      true,
					ExporterType: tracingExporter,
					Endpoint:     tracingEndpoint,
					SampleRate:   tracingSampleRate,
					ServiceName:  "cargoship",
					// #318: was hardcoded "v0.6.2", so every trace from every
					// release since has misreported the build. version.Version
					// is the canonical source (internal/version/version.txt),
					// and release.yml verifies it matches the pushed tag.
					ServiceVersion: "v" + versionpkg.Version,
				}

				// #1651: tracing.Config reads a rate of 0 as its default, 1.0, so
				// --tracing-sample-rate 0 recorded every trace. It records none: no
				// provider starts, and the spans go to otel's no-op one.
				if tracingSampleRate > 0 {
					tracerProvider, err := tracing.NewTracerProvider(ctx, tracingConfig)
					if err != nil {
						return fmt.Errorf("failed to initialize tracing: %w", err)
					}
					if tracerProvider != nil {
						defer func() {
							shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							if err := tracerProvider.Shutdown(shutdownCtx); err != nil {
								_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: failed to shutdown tracer: %v\n", err)
							}
						}()
					}
				}

				if !quiet {
					termsafe.Printf("🔍 Distributed Tracing: enabled\n")
					termsafe.Printf("   Exporter:          %s\n", tracingExporter)
					if tracingEndpoint != "" {
						termsafe.Printf("   Endpoint:          %s\n", tracingEndpoint)
					}
					termsafe.Printf("   Sample Rate:       %.0f%%\n\n", tracingSampleRate*100)
				}
			}

			// Initialize Prometheus metrics if enabled
			if prometheusAddr != "" {
				// CSH-SEC-007: the metrics endpoint is unauthenticated, so a
				// non-loopback bind was refused above unless the operator
				// allowed it (bindguard.Guard).
				metricsCollector = metrics.NewPrometheusCollector()

				// Start metrics HTTP server in background
				go func() {
					if err := metricsCollector.ServeMetrics(prometheusAddr); err != nil {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: metrics server failed: %v\n", err)
					}
				}()

				defer func() {
					shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if err := metricsCollector.Shutdown(shutdownCtx); err != nil {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: failed to shutdown metrics server: %v\n", err)
					}
				}()

				if !quiet {
					termsafe.Printf("📊 Prometheus Metrics: enabled\n")
					termsafe.Printf("   Endpoint:          %s\n\n", metricsCollector.GetMetricsURL())
				}

				// Record upload start
				metricsCollector.RecordUploadStart()
			}

			// Create KMS client if encryption is enabled (Issue #163)
			var kmsClient *kms.Client
			if encryptManifest && kmsKeyID != "" {
				// In the bucket's region, with the S3 client (#986).
				kmsClient = newKMSClient(awsCfg, s3Client, bucket)
			}

			// Issue #32: Build TierSelector if --auto-tier is enabled
			var tierSelector *pipeline.StorageTierSelector
			if autoTier {
				// Issue #168: tierMax, the --tier-max cap, was checked above. A
				// resume tiers by the thresholds the upload started with (#1628).
				tierSelector = &pipeline.StorageTierSelector{
					Enabled:         true,
					DefaultClass:    types.StorageClassStandard,
					HotDays:         hotDays,
					ColdDays:        coldDays,
					ArchiveDays:     archiveDays,
					MaxTier:         tierMax, // Issue #168: Apply tier cap
					FallbackToMtime: true,
				}
				// #1539: the shard estimate read its samples before the scan; the
				// scan tiers them from their access times before that read.
				tierSelector.PriorAccessTimes = estimateAtimes
				// #1825: a resume tiers the files its upload's first run scanned
				// by the access times that run tiered them by, which its state
				// records; a read since can have refreshed them.
				pipeline.KeepRecordedAccesses(tierSelector, resumed)

				if !quiet {
					termsafe.Println("📊 Automatic storage tier selection enabled")
					termsafe.Printf("   Hot threshold:     %d days (STANDARD)\n", hotDays)
					termsafe.Printf("   Cold threshold:    %d days (GLACIER)\n", coldDays)
					termsafe.Printf("   Archive threshold: %d days (DEEP_ARCHIVE)\n", archiveDays)
					if tierMax != "" {
						termsafe.Printf("   Maximum tier:      %s (capped)\n", tierMax)
					}
					termsafe.Println()
				}
			}

			// Issue #185: Extract DVC pipeline metadata before running the pipeline.
			var dvcPipelineData *manifest.DVCPipeline
			if dvcStage != "" {
				extracted, pipeErr := manifest.ExtractDVCPipeline(absPath, dvcStage)
				switch {
				case pipeErr != nil:
					// #2317: a dvc.yaml or dvc.lock that can't be read or parsed
					// was warned of, and the upload stored the tree with no DVC
					// metadata, though it was asked for, and exited 0.
					return fmt.Errorf("--dvc-stage %q: the DVC pipeline in %s can't be read: %w; fix it, or run "+
						"without --dvc-stage. Nothing was uploaded", dvcStage, absPath, pipeErr)
				case extracted.Command == "":
					// #1461: no dvc.yaml, or no such stage in it, was passed over
					// and the manifest recorded the stage name with no data. A
					// DVC stage always has a cmd.
					return fmt.Errorf("%w: --dvc-stage %q: no such stage in %s, or no such file",
						ErrUsage, dvcStage, filepath.Join(absPath, "dvc.yaml"))
				default:
					dvcPipelineData = extracted
					if !quiet && dvcPipelineData.Command != "" {
						lockShort := dvcPipelineData.LockHash
						if len(lockShort) > 8 {
							lockShort = lockShort[:8]
						}
						termsafe.Printf("📋 DVC stage: %s (%s)\n", dvcStage, lockShort)
					}
				}
			}

			// Issue #185: Extract Git metadata when --git-metadata is set.
			var gitMetadataData *manifest.GitMetadata
			if includeGitMetadata {
				extracted, gitErr := manifest.ExtractGitMetadata(absPath)
				switch {
				case errors.Is(gitErr, manifest.ErrNotGitWorkTree), errors.Is(gitErr, manifest.ErrNoGitCommit):
					// #1461: this was silent, and an empty record was kept. #2317:
					// then it warned, and the upload stored the tree with no git
					// metadata, though it was asked for, and exited 0. The source
					// is in no work tree with a commit: the flag can't apply to
					// it, as --dvc-stage can't to a stage that isn't there.
					return fmt.Errorf("%w: --git-metadata: %s is not in a git repository with a commit (%v), so there is "+
						"no git metadata to record; run it without --git-metadata. Nothing was uploaded", ErrUsage, absPath, gitErr)
				case gitErr != nil:
					// #2317 review: any other failure, as git's refusal of a
					// repository another user owns, or its timeout, is one to fix.
					return fmt.Errorf("--git-metadata: the git metadata of %s can't be read: %w; fix it, or run without "+
						"--git-metadata to upload it without. Nothing was uploaded", absPath, gitErr)
				default:
					gitMetadataData = extracted
					if !quiet && gitMetadataData.Commit != "" {
						commitShort := gitMetadataData.Commit
						if len(commitShort) > 12 {
							commitShort = commitShort[:12]
						}
						termsafe.Printf("🔖 Git commit: %s\n", commitShort)
					}
				}
			}

			// Issue #179: Incremental sync — determine which files need uploading.
			var includeOnlyFiles []string
			// planSkipped counts the entries the plan kept out of the change set
			// for not being regular files (#1818 review round 3), which the scan
			// of the set doesn't see.
			var planSkipped skippedEntries
			var prevUploadID, datasetID string
			var versionOrdinal int
			// parent is the stored state of the version --incremental builds on,
			// looked at again just before the new version is written (#1562, as
			// sync does since #1506); nil without one.
			var parent *syncParent
			// #1652: the versions are read as a restore reads them, so with a
			// KMS client even without encryption flags: an encrypted one may be
			// among them (building the client makes no request). #1625 review:
			// a resume's check of its version number too.
			readKMS := kmsClient
			if readKMS == nil {
				readKMS = newKMSClient(awsCfg, s3Client, bucket)
			}
			// #1625 review: a resumed run checks what `cargoship resume` checks:
			// the version it builds on, against the snapshot its upload saved
			// when it started (a new snapshot missed a change made since), and
			// that no other upload took its version number. #1795 review round
			// 2: with every check a resume makes, in the composition all three
			// resumes run (resumeGuards), before the plan: its --incremental
			// checks below were upload's own, and the other resumes lacked some.
			// #1761 review round 3: the --prev-manifest file is what the
			// version's data check falls back to when the stored manifest can't
			// be read, as --incremental's does.
			var numbered *numberCheck
			if resumed != nil {
				given := prevFile{m: prevLoaded, trust: trustPlaintext, trustKeys: trustKeys, allowMixed: allowMixedRoots}
				if parent, numbered, _, err = resumeGuards(ctx, cmd.ErrOrStderr(), s3Client, readKMS, resumed, role,
					incrementalWay{resumed: resumeUploadID}, given); err != nil {
					// #1786 review round 4: the upload completed after the check
					// above, which resumeGuards makes again first, as another run
					// of it can complete it. The run is set up as the resume, so
					// a source changed since is an error (completedSinceCheck).
					if done := (*pipeline.CompletedUploadError)(nil); errors.As(err, &done) {
						store := syncManifestStore{s3: s3Client, kms: readKMS, bucket: bucket, prefix: prefix}
						if err := completedSinceCheck(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), store, done, resumed, absPath); err != nil {
							return err
						}
						jsonRes.setCompleted(done)
						return nil
					}
					return err
				}
			}
			if incrementalMode {
				// #1652: the version it builds on is judged as sync judges its
				// parent: no weaker encryption than it, and a chain a read trusts.
				// #2363: and its encrypted versions by their key.
				guarded := syncManifestStore{s3: s3Client, kms: readKMS, bucket: bucket, prefix: prefix,
					parent: parentCheck{trust: trustPlaintext, notes: cmd.ErrOrStderr(), trustKeys: trustKeys,
						writerKeys: writerKeysOf(kmsKeyID), seals: encryptManifest}}
				located := prevManifestLocated(s3Client, bucket, prefix)
				// #2139 review of 7f3f385a, M1: a --prev-manifest that records
				// "/p" and was moved to the current layout is planned on as
				// before #2132, which HeldRooted marks it for.
				_, _ = manifest.HeldRooted(ctx, s3Client, bucket, prefix, prevLoaded)
				way := incrementalWay{resumed: resumeUploadID} // #1652 review round 3
				fetch := guarded.fetcherFor(prevLoaded)
				// #2141, option (c): a version built on a chain with a version
				// held rooted wouldn't restore that version's files, so this
				// upload stores a full version instead, which continues the
				// dataset (rootedFullVersion). A chain that can't be read is
				// left to the judgment below, which refuses one held rooted.
				// A resume keeps refusing one: resumeGuards judged its chain.
				var rooted *rootedFull
				if resumed == nil {
					var rerr error
					if fetch, rooted, rerr = rootedFullVersion(ctx, s3Client, bucket, prefix, prevLoaded, fetch); rerr != nil {
						return rerr
					}
				}
				if rooted == nil {
					_, _ = io.Copy(cmd.ErrOrStderr(), &mixedRootsNote)
				}
				locatedPrev := func(lctx context.Context, prev *manifest.Manifest) error {
					if resumed != nil {
						return nil // resumeGuards judged it, as every resume's
					}
					if err := located(lctx, prev); err != nil {
						return err
					}
					return refuseIncrementalDowngrade(prev, kmsKeyID, encryptManifest, way)
				}
				var plan *incrementalPlan
				if rooted != nil {
					plan, err = planFullVersion(ctx, prevLoaded, absPath, fetch, locatedPrev)
				} else {
					plan, err = planIncrementalFrom(ctx, cmd.ErrOrStderr(), prevLoaded, absPath, fetch, locatedPrev)
				}
				if err != nil {
					return err
				}
				// #1805 review round 2: files skipped on the word of the versions
				// before --prev-manifest's are skipped only once that chain is
				// judged and their data objects are found, before any "No
				// changes" exit too. Otherwise the plan compares with its own
				// files, and the judgment below refuses a chain a read refuses.
				// A full version skips none.
				if plan, err = trustChainPlan(ctx, cmd.ErrOrStderr(), plan, absPath, fetch,
					func(cctx context.Context, p *incrementalPlan) error {
						if _, err := guarded.guardedChain(cctx, p.prev, chainRole{name: incrementalRole.name}); err != nil {
							if errors.As(err, new(*rootedChainError)) { // #2139 review H1
								return fmt.Errorf("upload refused: %w. To back up this source, %s", err, way.full())
							}
							return err
						}
						return chainSkipsStored(cctx, s3Client, bucket, prefix, p)
					}); err != nil {
					return err
				}
				includeOnlyFiles = plan.files
				prevUploadID = plan.prevUploadID
				if !plan.full {
					// #1798 review round 2: the new version keeps the transfer mode
					// of the dataset it builds on, as sync's incrementals do.
					parentMode = incrementalParentMode(ctx, plan, func(fctx context.Context, id string) (*manifest.Manifest, error) {
						return manifest.DownloadFromS3(fctx, s3Client, bucket, prefix, id)
					})
					parentVersion = plan.prev
					keepsDeleted = plan.prev.TrackDeletes != nil && !*plan.prev.TrackDeletes
				} else {
					// #2141: it builds on nothing, and continues --prev-manifest.
					prevUploadID, fullVersion, replaces = "", true, plan.prev.UploadID
				}
				noChanges := len(includeOnlyFiles) == 0
				if noChanges && plan.full {
					return fmt.Errorf("refusing to upload a full version of %s in place of upload %s: the source holds no "+
						"files, and a full version of none records nothing, so the dataset would still hold every file "+
						"it holds now. Check that the source is mounted", absPath, plan.prev.UploadID)
				}
				if plan.full {
					// #2483 review, I1: guarded as a sync's full version is.
					// Nit 1: it says why once --prev-manifest is judged and the
					// guard passes, as a sync does (#1923).
					otherRoots, err := guardRootedFull(absPath, plan, rooted, maxDeletePercent)
					if err != nil {
						return err
					}
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  %s\n", rootedFullWarning(rooted.why))
					if otherRoots != "" {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  %s\n", otherRoots)
					}
					// #3053: and it records the time a read counts
					// --prev-manifest's version from: a read counts it from
					// there only while that version is stored. The #3089
					// review, round 6: as the read counts it, over the
					// destination's listing, read as the read reads it, and
					// none when that can't be listed or read. Round 7: as a
					// read of the full version's dataset counts it, over its
					// members.
					if notBefore, err = listedReplacedTime(ctx, cmd.ErrOrStderr(),
						func(lctx context.Context) ([]*manifest.Manifest, []unreadableManifest,
							map[string]manifest.ManifestSource, error) {
							return listUploadManifestSources(lctx, s3Client, readKMS, bucket, prefix)
						}, plan.prev, plan.datasetID, absPath); err != nil {
						return err
					}
				}
				// #1562, #1652 review: its stored state is recorded before it's
				// judged, so a change after the judgment is seen when the new
				// version is written, not taken as the baseline. The judgment
				// waits for the plan (#1652 review): a run with no changes
				// writes no version, so has none to judge it for. #1625: a
				// resumed run compares it with the snapshot its upload saved
				// instead. #1795 review round 2: a resumed run's checks are
				// resumeGuards', above.
				//
				// #1818 review round 4: #1746's check of its data objects runs
				// before the "No changes" exit too, at the cost of the one
				// listing. That exit said a version with an object gone was
				// unchanged, and exited 0, every run, and a path now a link
				// that only that version recorded was said to stand.
				if resumed == nil && !plan.full {
					checked := role
					checked.unchanged = noChanges
					if parent, err = incrementalParent(ctx, cmd.ErrOrStderr(), s3Client, bucket, prefix, prevUploadID, checked); err != nil {
						return err
					}
					if !noChanges {
						chain, err := judgeIncrementalParent(ctx, guarded, plan.prev, way)
						if err != nil {
							return err
						}
						// #1827: nor one whose chain already doesn't share one source root.
						if err := refuseMixedChain(cmd.ErrOrStderr(), plan.prev, chain, mixedRootsRuleOf(allowMixedRoots), way); err != nil {
							return err
						}
						// #2151: nor one whose objects the new version's readers
						// would read where its versions don't store them.
						if err := refuseMisreadChain(bucket, prefix, chain, way.full()); err != nil {
							return fmt.Errorf("upload refused: %w", err)
						}
					}
					// #1746: nor one an interrupted delete left without its data, as
					// sync refuses since #1638. #1761 review round 2: judged by the
					// manifest the destination holds, which `cargoship balance`
					// rewrites, not by the --prev-manifest file.
					prevEncrypted := plan.prev.Encryption != nil && plan.prev.Encryption.ManifestEncrypted
					if err := checkIncrementalParentData(ctx, cmd.ErrOrStderr(), parent, checked, plan.prev,
						storedVersion(guarded, prevUploadID, prevEncrypted)); err != nil {
						return lostNotRegular(err, plan, prefix)
					}
				}
				planSkipped = noteNotRegular(cmd.ErrOrStderr(), plan.notRegular)
				// #2660: and the restore's temporary files the plan left out,
				// which the scan of the change set doesn't see.
				planSkipped.RestoreTemps = noteRestoreTemps(cmd.ErrOrStderr(), plan.restoreTemps)

				if !quiet && plan.full {
					termsafe.Printf("📊 Full version: %d files (#2141)\n\n", len(plan.files))
				} else if !quiet {
					stats := plan.stats
					termsafe.Printf("📊 Incremental Scan:\n")
					termsafe.Printf("   Files scanned:     %d\n", stats.FilesScanned)
					termsafe.Printf("   Unchanged (skip):  %d (%.2f GB saved)\n",
						stats.FilesSkipped, float64(stats.BytesSaved)/(1024*1024*1024))
					if stats.NotRegular > 0 {
						termsafe.Printf("   Not regular files: %d (not stored)\n", stats.NotRegular)
					}
					termsafe.Printf("   Changed (upload):  %d\n\n", stats.FilesUploaded)
				}
				// #1959 review round 2: with none of the files the interrupted
				// run was storing in the source either, which is what a volume
				// that isn't mounted looks like, the resume is refused and keeps
				// its state, as `cargoship resume` refuses it (replanResume).
				// It removed the state, saying nothing had changed.
				// Round 3: with them there, as the version it builds on has them,
				// there is nothing to upload, and storing them would only copy
				// that version's.
				if noChanges && resumeUploadID != "" {
					var planned, present int
					if resumed != nil && resumed.Settings != nil {
						before := resumed.Settings.IncludeOnlyFiles
						planned, present = len(before), len(keptPlanned(nil, before, absPath))
					}
					if planned > 0 && present == 0 {
						return &nothingLeftError{uploadID: resumeUploadID, prevUploadID: prevUploadID, root: absPath,
							planned: planned, upload: uploadURL(bucket, prefix, resumeUploadID),
							again: incrementalWay{resumed: resumeUploadID}.again(resumeUploadID)}
					}
					// #1623 review; #1889: after the counts and notes, as a run
					// with no changes prints them.
					return nothingToResume(bucket, prefix, resumeUploadID, prevUploadID, planned-present)
				}
				// #1002: an empty change set means there is nothing to upload. It
				// reached the pipeline as an empty IncludeOnlyFiles, which the
				// scanner reads as "every file", so it ran a full upload labelled
				// incremental.
				if noChanges {
					if !quiet {
						termsafe.Printf("✅ No changes since upload %s: nothing to upload.\n", prevUploadID)
					}
					jsonRes.Unchanged, jsonRes.PreviousUploadID = true, prevUploadID
					jsonRes.Skipped = planSkipped
					// #2320: how the dataset it follows stores its files: prev's,
					// or its chain's for a prev of deletions only.
					jsonRes.Direct = parentMode == resume.TransferModeDirect
					return nil
				}
				// #2483 review round 2, nit 2: what kind of version it stores,
				// and why a full one in place of a version built on
				// --prev-manifest, as sync's --json says.
				jsonRes.SyncType = manifest.SyncTypeIncremental
				if plan.full {
					jsonRes.SyncType, jsonRes.FullVersionReason = manifest.SyncTypeFull, rootedFullWarning(rooted.why)
				}
				// #1562: numbered after the dataset's HEAD, not after --prev-manifest.
				var heads datasetHeads
				datasetID, versionOrdinal, heads = versionFromHead(ctx, cmd.ErrOrStderr(), plan, func(lctx context.Context) ([]*manifest.Manifest, error) {
					return manifest.ListAllManifestsWithDecryption(lctx, guarded.s3, guarded.kmsClient(), guarded.bucket, guarded.prefix)
				})
				// #3166 review round 10: nor past a manifest the format floor
				// refuses, which may be one, as sync is refused on it.
				if err := refuseFloorUnread(heads.unread, way); err != nil {
					return err
				}
				// #1652 review: and so no weaker than any version it follows as
				// HEAD, nor than a manifest that can't be read, which may be one.
				if resumed == nil {
					if err := refuseHeadDowngrade(heads.versions, prevUploadID, kmsKeyID, encryptManifest, way); err != nil {
						return err
					}
					if err := refuseUnreadHeadDowngrade(ctx, guarded.s3, bucket, prefix, heads.unread, kmsKeyID, encryptManifest, way); err != nil {
						return err
					}
				}
			}

			// Issue #168: Show the cost warning and ask for confirmation. #1014: every
			// upload path now stores data in the class --auto-tier selects, with either
			// strategy, so the prompt covers --auto-tier itself, not only tier-aware.
			// #1242: only --yes, or a --tier-max that keeps data out of the archive
			// classes, skips it. --quiet, an output preference, used to skip it too.
			if autoTierMayArchive(tierSelector) && !skipConfirmation {
				if !isInteractive(cmd.InOrStdin()) {
					return fmt.Errorf("%w: --auto-tier can store GLACIER and DEEP_ARCHIVE objects, and there is no terminal "+
						"to confirm that on: pass --yes to accept, or --tier-max STANDARD_IA to keep data out of the archive classes",
						ErrUsage)
				}
				if err := confirmAutoTier(cmd.InOrStdin(), cmd.OutOrStdout(), tierSelector, tierStrategy); err != nil {
					return err
				}
			}

			// Create the pipeline config. #1038: it starts from
			// the archive defaults every upload command shares (real S3, manifest,
			// checksums, frames, sharding); the flags below set the rest.
			pipelineConfig := pipeline.DefaultUploadConfig()
			pipelineConfig.ScannerWorkers = 4
			pipelineConfig.ArchiverWorkers = 4
			pipelineConfig.UploaderWorkers = 4
			pipelineConfig.S3Bucket = bucket
			pipelineConfig.S3Prefix = prefix
			pipelineConfig.S3Region = region
			pipelineConfig.WriterID = resolvedWriterID
			pipelineConfig.S3Client = incrementalGuard(parent, s3Client, role, numbered) // #1562: s3Client without a parent
			pipelineConfig.S3StorageClass = storageClass
			pipelineConfig.TierSelector = tierSelector         // Issue #32: Automatic tier selection
			pipelineConfig.TierChunkingStrategy = tierStrategy // Issue #164: Tier chunking strategy

			// Issue #163: KMS encryption configuration
			pipelineConfig.KMSKeyID = kmsKeyID
			pipelineConfig.EncryptManifest = encryptManifest
			pipelineConfig.KMSClient = kmsClient
			// #2381 review: a resume reads the other uploads' manifests under
			// the prefix, encrypted ones too, whatever this upload's encryption.
			pipelineConfig.ReadKMSClient = readKMS

			// Issue #108: Deduplication configuration. #2313: a resume's is its
			// upload's.
			pipelineConfig.EnableDeduplication = store.dedup

			// Issue #179: Incremental sync configuration
			pipelineConfig.IncludeOnlyFiles = includeOnlyFiles
			pipelineConfig.SyncType = func() string {
				if incrementalMode && !fullVersion {
					return "incremental"
				}
				return "full"
			}()
			pipelineConfig.PreviousUploadID = prevUploadID
			if fullVersion {
				// #2483 review, nit 5: as a sync's full version records them.
				// It continues --prev-manifest's line, which an incremental
				// of it would have, and keeps a file deleted from the source,
				// as upload --incremental does: `dataset prune` judges the
				// files it leaves out by them (descendantIndex, KeepsDeletedFiles).
				keeps := false
				pipelineConfig.Replaces, pipelineConfig.TrackDeletes = replaces, &keeps
				pipelineConfig.NotBefore = notBefore // #3053
			} else if keepsDeleted {
				// #2483 review round 2, I3: as the version it builds on records.
				// Only then: an upload --incremental on a version that records
				// nothing records nothing, as before, so prune judges the chains
				// written before this as it did.
				keeps := false
				pipelineConfig.TrackDeletes = &keeps
			}
			if incrementalMode && cmd.Flags().Changed("max-delete-percent") {
				// #2483 review round 2, nit 1: as sync's, it is also the largest
				// share of the run's files it may leave out because they
				// vanished, were replaced or changed while it read them (#1766).
				// Unset, the default cap applies, as before.
				pipelineConfig.MaxDeletePercent = maxDeletePercent
			}
			if incrementalMode {
				// #1827: recorded in the resume state, so a resume builds on a
				// chain of two source roots only when this upload may.
				allow := allowMixedRoots
				pipelineConfig.AllowMixedRoots = &allow
			}
			// #1002: the delta joins its predecessor's dataset (#521); unset, it
			// started a new dataset of its own as v1.
			pipelineConfig.DatasetID = datasetID
			pipelineConfig.VersionOrdinal = versionOrdinal

			// v0.6.2: Advanced transporter
			pipelineConfig.Transporter = transporter

			// Sharding configuration (Issue #95)
			pipelineConfig.ShardCount = shardCount
			// #1968: a resume packs the files as the upload did; upload takes
			// no --chunk-size-mb, so a new upload's are adaptive (0).
			pipelineConfig.ForceChunkSizeMB = resumeChunkSizeMB

			// #316: shard strategy and compression level now reach the
			// archiver. Both flags were accepted and discarded before this.
			// #2386: a resume's are its upload's, and so is its frame size.
			pipelineConfig.ShardStrategy = chunks.shardStrategy
			pipelineConfig.CompressionLevel = chunks.compressionLevel

			// #436: random-access frame index size (0 = single frame/chunk).
			pipelineConfig.FrameSize = chunks.frameSize

			// Progress tracking
			pipelineConfig.EnableProgress = !quiet
			pipelineConfig.Quiet = quiet                    // #1254: the pipeline's own lines too
			pipelineConfig.ProgressInterval = 100 * 1000000 // 100ms in nanoseconds

			// Chunking and buffering
			pipelineConfig.ChunkBufferSize = 100
			pipelineConfig.ArchiveBufferSize = 100
			pipelineConfig.ResultBufferSize = 200

			// Issue #30: AI file-type detection (nil unless the config has a
			// `magika:` block), threaded through to the scanner.
			pipelineConfig.MagikaConfig = magikaConfigFromViper()

			// #424: real congestion control on the upload path (--optimization,
			// --congestion-control). The multi-prefix uploader paces each stream
			// through a BBR-fed pacer and backs off on S3 503 SlowDown.
			pipelineConfig.EnableOptimization = enableOptimization
			pipelineConfig.CongestionControl = congestionControl

			// Manifest generation
			pipelineConfig.EnablePartialManifest = true
			pipelineConfig.PartialManifestSaveInterval = 30 * time.Second
			pipelineConfig.SourcePath = absPath
			pipelineConfig.SourceLink = root.Link() // #1359

			// #271: per-file content checksums (on by default; --no-file-checksums
			// opts out). #2313: a resume's are its upload's.
			pipelineConfig.FileChecksums = store.fileChecksums

			// Cleanup on failure
			pipelineConfig.CleanupOnFailure = true

			// Issue #166: Direct upload optimization
			// #1044: Changed() made --direct-upload=false force direct mode.
			pipelineConfig.EnableDirectUpload = directUpload
			pipelineConfig.ForceDirectUpload = forceDirectUpload
			pipelineConfig.EnableAutoDirectUpload = true // Auto-enable when thresholds met
			// #316: these two were advertised but never read, so the
			// pipeline always used its own defaults (500MB / 256 workers).
			pipelineConfig.DirectUploadThresholdMB = directThresholdMB
			pipelineConfig.DirectUploadWorkers = func() int { v, _ := cmd.Flags().GetInt("direct-upload-workers"); return v }()
			// #1243: an explicit --direct-upload=false never uses direct mode, and
			// threshold 0 turns only the automatic choice off. #1845 review: on
			// an incremental, these and --direct-upload or --force-direct-upload
			// choose the mode outright, so one that differs from the dataset's
			// mixes it, and says so. #1854: a warning that a version mixes its
			// dataset changes what prune can do, so it goes to stderr even
			// under --quiet. #1888: so does one that gives the dataset an
			// encrypted manifest, which prune refuses whatever it would keep,
			// so a mix with --encrypt-manifest says that, not how to prune.
			warn := cmd.ErrOrStderr()
			switch {
			case noDirectUpload:
				pipeline.RequireChunkedUpload(pipelineConfig)
				switch {
				case parentMode == resume.TransferModeDirect && encryptManifest:
					_, _ = fmt.Fprint(warn, encryptManifestModeNotice())
				case parentMode == resume.TransferModeDirect:
					_, _ = fmt.Fprint(warn, incrementalModeMixNotice("--direct-upload=false", parentMode, uploadFullVersionHow))
				case !quiet:
					termsafe.Println("📦 --direct-upload=false: packing every file into chunks")
				}
			case directThresholdMB == 0:
				pipeline.DisableAutoDirectUpload(pipelineConfig)
				switch {
				case parentMode == resume.TransferModeDirect && encryptManifest:
					_, _ = fmt.Fprint(warn, encryptManifestModeNotice())
				case parentMode == resume.TransferModeDirect:
					_, _ = fmt.Fprint(warn, incrementalModeMixNotice("--direct-upload-threshold-mb 0", parentMode, uploadFullVersionHow))
				}
			case forceDirectUpload || directUpload:
				if parentMode == resume.TransferModeChunked {
					flag := "--direct-upload"
					if forceDirectUpload {
						flag = "--force-direct-upload"
					}
					_, _ = fmt.Fprint(warn, incrementalModeMixNotice(flag, parentMode, uploadFullVersionHow))
				}
			case parentMode == resume.TransferModeChunked:
				// #1798 review round 2: an incremental keeps the transfer mode of
				// the dataset it builds on, so a dataset's mode changes only at a
				// full version, as sync's do. It chose afresh from the tree, so a
				// version of a direct dataset with a chunk-only flag, or after the
				// tree crossed a direct-mode threshold, mixed the dataset, and
				// prune refuses to compact a mixed chain.
				pipeline.DisableAutoDirectUpload(pipelineConfig)
			case parentMode == resume.TransferModeDirect:
				pipeline.KeepDirectUpload(pipelineConfig)
				switch {
				case encryptManifest:
					_, _ = fmt.Fprint(warn, encryptManifestModeNotice())
				case len(chunkFlags) > 0 && !quiet:
					_, _ = fmt.Fprint(cmd.OutOrStdout(), chunkFlagsDeferredNotice(chunkFlags, uploadFullVersionHow))
				}
			case len(chunkFlags) > 0:
				// #1461: a chunk-only flag was set, so pack the tree into chunks
				// rather than drop the flag in automatic direct mode.
				pipeline.DisableAutoDirectUpload(pipelineConfig)
				if !quiet {
					termsafe.Printf("📦 %s %s chunks: packing every file into chunks, not direct objects\n",
						strings.Join(chunkFlags, ", "), shapesVerb(chunkFlags))
				}
			}
			// #1888: of a dataset that isn't direct, which the switch warned of.
			if line := addedEncryptionNotice(parentVersion, encryptManifest, parentMode == resume.TransferModeDirect); line != "" {
				_, _ = fmt.Fprint(warn, line)
			}
			pipeline.KeepTransferMode(pipelineConfig, resumeMode) // #1282
			if modeListed {
				// #2022: what the listing that judged the chunk flags found,
				// so the pipeline doesn't list again and find another mode.
				pipeline.KeepListedTransferMode(pipelineConfig, resumeUploadID, listedMode)
			}
			// #2937: a tuning flag given that the mode kept above leaves unused.
			_, _ = fmt.Fprint(warn, droppedTuningNotice(cmd, keptMode{resumed: resumeMode, listed: listedMode, uploadID: resumeUploadID,
				dataset: parentMode, modeChosen: noDirectUpload || directThresholdMB == 0 || forceDirectUpload || directUpload}))

			// Issue #183: DVC budget integration
			pipelineConfig.ProjectID = dvcProject
			pipelineConfig.Tags = uploadTagMap

			// Issue #185: DVC pipeline and Git metadata
			pipelineConfig.DVCPipelineData = dvcPipelineData
			pipelineConfig.GitMetadataData = gitMetadataData

			// #1044: --tracing set up the exporter but never turned the
			// pipeline's spans on, so it exported nothing from the upload.
			pipelineConfig.EnableTracing = enableTracing

			// #1037: under --encrypt-manifest every file goes into chunks, whose keys
			// name no file. The small-file fast path stored each file as an object
			// named by its path, listable without KMS.
			if encryptManifest {
				pipeline.RequireChunkedUpload(pipelineConfig)
				if !quiet {
					termsafe.Println("🔒 --encrypt-manifest: packing every file into chunks (direct upload would name objects after files)")
				}
			}

			if !quiet {
				// #1632: a direct upload makes no chunk to shard or compress, so
				// the shard analysis, count and strategy and the compression
				// level are the chunked path's only.
				direct := plannedDirectUpload(pipelineConfig, absPath, shardEstimate, resumeUploadID != "" && resumeMode == "")
				if shardEstimate != nil && !direct {
					termsafe.Printf("\n📊 Auto-selected shard count: %d\n\n", shardEstimate.ShardCount)
					termsafe.Println(shardEstimate.Rationale)
					for _, warning := range shardEstimate.Warnings {
						termsafe.Printf("⚠️  %s\n", warning)
					}
					termsafe.Println()
				}
				termsafe.Printf("🚢 Upload Configuration:\n")
				termsafe.Printf("   Source:            %s\n", absPath)
				if root.IsLink() {
					termsafe.Printf("                      (followed from the symbolic link %s)\n", root.Given)
				}
				termsafe.Printf("   Destination:       s3://%s/%s\n", bucket, prefix)
				if direct {
					termsafe.Printf("   Storage:           %s\n", manifest.DirectStorageLabel)
					termsafe.Printf("   Compression:       none (each file is stored as it is)\n")
				} else {
					// Show whether shard count was auto-selected or manual
					if cmd.Flags().Changed("shard-count") {
						termsafe.Printf("   Shard Count:       %d (manual)\n", shardCount)
					} else {
						termsafe.Printf("   Shard Count:       %d (auto-selected)\n", shardCount)
					}
					termsafe.Printf("   Shard Strategy:    %s\n", chunks.shardStrategy)
					// #316: report what compression will actually do. zstd has only
					// four tiers, so echoing the requested number alone would imply
					// finer control than exists.
					if chunks.compressionLevel != 0 {
						termsafe.Printf("   Compression Level: %d (zstd %s, fixed — content-aware selection off)\n",
							chunks.compressionLevel, pipeline.EffectiveZstdTier(chunks.compressionLevel))
					} else {
						termsafe.Printf("   Compression Level: content-aware (per chunk, zstd 1-9)\n")
					}
				}
				termsafe.Printf("   Storage Class:     %s\n\n", storageClass)
			}

			// #1077: the lifecycle tag on data objects is opt-in, so a default
			// upload never needs s3:PutObjectTagging. #2313: a resume tags as its
			// upload did.
			pipelineConfig.TagChunks = store.tagChunks

			// #119: resume the detected interrupted upload — reuse its UploadID so
			// the pipeline loads that upload's S3 partial manifest and skips the
			// chunks already uploaded, transferring only the remainder.
			var frameWarn bytes.Buffer
			if resumeUploadID != "" {
				pipelineConfig.UploadID = resumeUploadID
				pipelineConfig.ResumeMode = true
				pipelineConfig.ResumeUploadID = resumeUploadID
				// #2202: and the provenance it was started with, unless this
				// run extracted its own. #3154 review, round 4: and the trust
				// flags this run was given (keepResumedRun).
				keepResumedRun(pipelineConfig, resumed, prevFile{trust: trustPlaintext, trustKeys: trustKeys})
				// #2386: the frame size resumeChunkSettings kept is the
				// state's, or the default for one below the minimum, which
				// is warned of once the pipeline is set up (#2100 review).
				if resumed != nil && resumed.Settings != nil {
					pipelineConfig.FrameSize = pipeline.ResumeFrameSize(resumeUploadID, resumed.Settings.FrameSize, &frameWarn)
				}
			}

			// #2880: the gate's reservation of what it lets through, if it made
			// one, and the manager that made it.
			var budgetHold *cost.BudgetHold
			var gateMgr *cost.Manager
			// #629: pre-write cap gate — refuse an upload that would exceed the
			// project's configured volume quota / cost budget, before any bytes move.
			// No-op when no cap is set; --ignore-budget overrides. #1078: a budget
			// store that can't be loaded refuses the upload instead of skipping
			// the gate.
			if !ignoreBudget {
				mgr, mErr := loadBudgetGate(ctx, cmd.ErrOrStderr(), "upload")
				if mErr != nil {
					return mErr
				}
				if mgr != nil {
					var srcBytes int64
					// #2609: the files the pipeline stores, an incremental's
					// changed files (IncludeOnlyFiles) and not the whole
					// source, as a resume's gate scans them (#2097). Its
					// direct-or-chunked choice (gateObjects) is the
					// pipeline's for those files too.
					sf, sErr := gateScan(absPath, pipelineConfig)
					if sErr != nil {
						return gateScanError("upload", absPath, sErr) // #1682
					}
					for _, f := range sf {
						srcBytes += f.Size
					}
					// #1294: a direct upload stores each file as its own object.
					// #1443: --auto-tier at its dearest class, not STANDARD.
					load := budgetLoad{sizeGB: float64(srcBytes) / (1024 * 1024 * 1024),
						objects: gateObjects(ctx, pipelineConfig, absPath, len(sf)), classes: autoTierClasses(tierSelector)}
					load.small = smallFiles(load.objects, sf)                             // #2198
					load.members = gateMembers(load.objects, pipelineConfig, absPath, sf) // #1970
					// #2199: a resume's record books what the interrupted runs
					// stored from when the first started, so the gate does.
					// #2880 review: a resume names its upload even with no
					// local state, so the gate replaces the reservation its
					// stopped run left rather than counting it too.
					load.uploadID = resumeUploadID
					load.location = cost.UploadLocation(bucket, prefix) // #3018
					load = resumedLoad(load, resumed)
					hold, err := enforceBudgetCaps(ctx, cmd.ErrOrStderr(), mgr, dvcProject, cargoconfig.StorageClass(storageClass), region, load)
					if err != nil {
						return err
					}
					// #2880: ended once the run returns: released after its
					// record, or left for its resume (endBudgetHold).
					budgetHold, gateMgr = hold, mgr
					defer endBudgetHold(cmd.ErrOrStderr(), hold)
				}
			}

			// Create pipeline
			pipe, err := pipeline.NewPipeline(pipelineConfig)
			if err != nil {
				// Completed since the check above (#1786 review round 3).
				if done := (*pipeline.CompletedUploadError)(nil); errors.As(err, &done) {
					// #2880 review, round 5: by the run that completed it,
					// which records it, so nothing is left to resume.
					completedBudgetHold(cmd.ErrOrStderr(), budgetHold, ledgerRecords(cmd.ErrOrStderr(), gateMgr, done.UploadID),
						cost.UploadLocation(bucket, prefix))
					store := syncManifestStore{s3: s3Client, kms: newKMSClient(awsCfg, s3Client, bucket), bucket: bucket, prefix: prefix}
					if err := completedSinceCheck(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), store, done, resumed, absPath); err != nil {
						return err
					}
					jsonRes.setCompleted(done)
					return nil
				}
				return fmt.Errorf("failed to create pipeline: %w", err)
			}
			// #3155 review, round 3: the lock of the upload's runs under this
			// state directory (#3137) is held until the command returns, past the
			// deletes a refused version makes once the run returns
			// (refusedRun), which so run under it, as the run's own cleanup does.
			defer func() { _ = pipe.Close() }()
			_, _ = frameWarn.WriteTo(cmd.ErrOrStderr())
			jsonRes.UploadID = pipelineConfig.UploadID // #1279: a failure can name it
			// #1625: the version this upload builds on, as it is stored now,
			// so a resume compares it with that. A resumed run keeps the one
			// its upload saved when it started.
			if resumeUploadID == "" {
				dropSnapshot := saveParentSnapshot(cmd.ErrOrStderr(), pipelineConfig.UploadID, parent, "")
				defer dropSnapshot()
			}

			// Setup progress tracking with per-shard visibility
			if !quiet {
				// Check if stdout is a TTY (terminal detection)
				if term.IsTerminal(int(os.Stdout.Fd())) {
					// #1279: the writer as it is now (stderr under --json), so a
					// tick that lands after the run can't write into the JSON.
					pipe.SetProgressCallback(uploadProgressLine(cmd.OutOrStdout()))
				}
			}

			// Run pipeline. #1244: SIGINT or SIGTERM cancels the run, which keeps
			// what it stored and saves the resume state, and the upload exits 130
			// or 143. It used to run on a context nothing cancelled, so a signal
			// killed it mid-run and saved nothing. Only the run is covered: Ctrl-C
			// at a prompt still ends the process at once.
			runCtx, caughtSignal, stopSignals := signalHandler(ctx)
			boundBudgetHolds(runCtx, budgetHold)                                   // #2991: its end, after a signal
			nameBudgetHold(cmd.ErrOrStderr(), budgetHold, pipelineConfig.UploadID) // #2880 review
			result, err := pipe.Run(runCtx, absPath)
			ranBudgetHold(cmd.ErrOrStderr(), budgetHold, result, cost.UploadLocation(bucket, prefix)) // #2880 review: by what the run stored
			// #2710: the handler is held until the run's cost is recorded,
			// below (holdSignals). A run that saw the signal's cancellation
			// finds it caught now: the handler records it first.
			sig := caughtSignal()
			if interruptedRun(sig, result, err) {
				stopSignals()
				if metricsCollector != nil {
					metricsCollector.RecordUploadError(ctx, pipelineConfig.UploadID, "interrupted", "pipeline")
				}
				// #2392: saved, or stopped before it saved one. #3182: or as it
				// wrote its final manifest, which S3 may yet store.
				return uploadInterrupted(sig, pipelineConfig.UploadID, result, "")
			}
			// The run failed on its own, and that failure is reported (#2038
			// review). One that completed stands, and stops once its cost is
			// recorded, below (#2754 review).
			var said os.Signal
			if sig != nil && !runCompleted(result, err) {
				warnSignalOnFailure(cmd.ErrOrStderr(), sig, "upload "+pipelineConfig.UploadID)
				said = sig
			}
			runErr := err
			held := holdSignals(caughtSignal, stopSignals, said, func(late os.Signal) {
				warnRunSignal(cmd.ErrOrStderr(), late, pipelineConfig.UploadID, result, runErr)
			})
			defer held.end()
			if err != nil {
				// Record error metrics if enabled. result may be nil when the
				// pipeline fails before producing one (e.g. stage startup), so
				// guard the UploadID access.
				if metricsCollector != nil {
					uploadID := ""
					if result != nil {
						uploadID = result.UploadID
					}
					metricsCollector.RecordUploadError(ctx, uploadID, "pipeline_error", "pipeline")
				}
				// #1239: the source held entries but none the upload can store. The
				// error says so in full; "pipeline failed" would suggest a fault.
				var nothing *manifest.NothingToUploadError
				if errors.As(err, &nothing) {
					return nothing
				}
				return fmt.Errorf("pipeline failed: %w", err)
			}

			if !result.Success {
				// Record error metrics if enabled
				if metricsCollector != nil {
					metricsCollector.RecordUploadError(ctx, result.UploadID, "upload_failed", "pipeline")
				}
				// #2483 review round 2, nit 1: --incremental's refusal of a run
				// that left out more than its share names the flag that sets it.
				if incrementalMode {
					nameSkipCap(result.Errors)
				}
				// #1562: the version --incremental builds on changed, so this one
				// wasn't recorded, and what it stored is removed. #1625 review: or
				// another upload took the resumed version's number, or that
				// couldn't be checked.
				// #2050 review round 1: a cycle's leftovers are recorded as the
				// upload is below (recordUploadCost).
				held := completedCost{projectID: dvcProject, storageClass: storageClass, region: region,
					uploadID: result.UploadID, location: cost.UploadLocation(bucket, prefix),
					resumed: resumedRunOf(resumed, result), hold: budgetHold, started: result.Started} // #2199, #2880 review, #3011
				if dvcProject != "" {
					held.tags = uploadTagMap
				}
				if refused := refusedRun(ctx, s3Client, bucket, prefix, result.UploadID, result.Errors, role, resumed,
					heldRecorder(runCtx, cmd.ErrOrStderr(), nil, held), budgetHold); refused != nil {
					return refused
				}
				// #1622, #1651: the final manifest may be stored. Nothing was
				// deleted, and --resume finishes the upload either way.
				if u := unconfirmedManifest(result); u != nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "\n⚠️  Upload %s: the final manifest is unconfirmed\n", result.UploadID)
					return fmt.Errorf("%w. Run the same command with --resume: it writes the manifest if it isn't stored, "+
						"and if it is, says the upload already completed, which it then is", u)
				}

				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "\n❌ Upload failed\n")
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "   Errors: %d\n", len(result.Errors))
				for i, err := range result.Errors {
					if i < 5 { // Show first 5 errors
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "   • %v\n", err)
					}
				}
				if len(result.Errors) > 5 {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "   ... and %d more errors\n", len(result.Errors)-5)
				}
				// #1359: and what the cleanup left in S3, however many errors
				// there are. #3154: a resume's error of a manifest stored while
				// it ran as it is.
				return pipelineFailure(result)
			}

			// #246: record this upload's cost against its project budget so
			// `cargoship budget status <project>` reflects real spend and it
			// persists across runs. #1211: also without --project when a budget
			// store exists, so the upload counts toward the global ceiling
			// (#1204's rule for sync); an unbudgeted upload never creates a
			// store. --tag labels a project's record only, as its warning
			// above says. Best-effort: the upload already succeeded, so a
			// recording error is a warning, never a command failure.
			// #1438: a resume records the whole upload, not only what it sent.
			// #1702: its storage priced on what S3 stores of it.
			uploadedBytes, uploadedStored := result.TotalBytes, result.StoredBytes()
			if resumeUploadID != "" {
				uploadedBytes = resumeRecordedBytes(pipe.GetManifest(), result, uploadedBytes)
				uploadedStored = resumeRecordedStored(pipe.GetManifest(), result, uploadedStored)
			}
			// #2199: and what the interrupted runs stored booked from when the
			// first one started.
			location, run := cost.UploadLocation(bucket, prefix), resumedRunOf(resumed, result)
			// #2754 review, round 2: under runCtx, which a signal the handler
			// holds cancels, so the signal cuts the record's live prices
			// short, and the record takes the table's (costRecordContexts).
			recorded := costUntracked // #2754 review, round 3, 2
			if dvcProject != "" {
				recorded = recordUploadCost(runCtx, cmd, dvcProject, storageClass, region, location, result, uploadedBytes,
					uploadedStored, uploadTagMap, run, budgetHold)
			} else if budgetStoreExists() {
				recorded = recordUploadCost(runCtx, cmd, "", storageClass, region, location, result, uploadedBytes, uploadedStored,
					nil, run, budgetHold)
			}
			if recorded == costRecorded {
				budgetHold.Recorded() // #2880 review: the reservation may go
			} else {
				// #2880 review, round 3: complete, and no record counts it.
				unrecordedBudgetHold(cmd.ErrOrStderr(), budgetHold, location)
			}
			// #1279: the result object --json prints.
			setJSONResult := func() {
				jsonRes.setFromPipeline(pipe, result, encryptManifest)
				jsonRes.Skipped.Symlinks += planSkipped.Symlinks // #1818 review round 3
				jsonRes.Skipped.Special += planSkipped.Special
				jsonRes.Skipped.RestoreTemps += planSkipped.RestoreTemps // #2660
				jsonRes.PreviousUploadID = prevUploadID
			}
			// #2710: recorded, so a signal from here on has its default
			// handling again. #2754 review: one caught since the run stops it
			// here, as the signal asks, with the upload and its record kept.
			// It was only said, and the run went on to store its manifest
			// again (--dvc-auto) and exit 0. The files it left out, which the
			// summary would follow with, still exit 1.
			if late := held.release(); late != nil {
				steps := uploadSteps{dvcAuto: dvcAuto, dvcFiles: generateDVCFiles, dvcDir: dvcOutputDir, source: absPath,
					metrics: metricsCollector != nil, url: uploadURL(bucket, prefix, result.UploadID)}
				warnStoppedAfterRecord(cmd.ErrOrStderr(), late, result.UploadID, recorded, uploadStepsLeft(steps))
				if !quiet {
					printLegacyKept(termsafe.Stdout(), result.LegacyKept) // #2312: what it left in S3, as the summary says
				}
				setJSONResult()
				// #2754 review, round 3, 4: a DVC step it asked for, left
				// untaken, exits 1, as one that fails does (#2213).
				return uploadOutcome(cmd.ErrOrStderr(), result, bucket, prefix, skippedSteps(late, steps))
			}

			// #2213: a DVC step that was asked for and failed fails the run
			// (exit 1) once the rest is done, with the upload kept. It only
			// warned, and the upload exited 0.
			var dvcFailed error

			// v0.13.0: DVC auto-annotation — annotate each FileEntry with its DVC stage
			// by parsing dvc.yaml, then re-upload the manifest to S3 so that
			// cargoship dvc stages / restore --dvc-stage work correctly.
			if dvcAuto && result.Success {
				if m := pipe.GetManifest(); m != nil {
					stored, _ := pipe.StoredManifest()
					manifest.AnnotateFilesWithDVCStages(m.Files, absPath)
					// #1001: rewrite through the same encrypt-or-fail rule as the
					// pipeline's own manifest upload; this used the plaintext
					// UploadToS3 and left a readable manifest.json.gz next to the
					// encrypted one.
					var mk encryption.KMSClient // a nil *kms.Client must stay a nil interface
					if kmsClient != nil {
						mk = kmsClient
					}
					if rerr := rewriteFinalManifest(ctx, s3Client, mk, m, encryptManifest, stored); rerr != nil {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
							"⚠️  DVC annotation manifest re-upload failed: %v\n", rerr)
						dvcFailed = fmt.Errorf("--dvc-auto failed: the stage annotations weren't stored: %w", rerr)
					} else if !quiet {
						termsafe.Println("📋 DVC stage annotations written to manifest")
					}
				}
			}

			// Issue #180: Generate DVC .dvc sidecar files after a successful upload.
			if generateDVCFiles && result.Success {
				outDir := dvcOutputDir
				if outDir == "" {
					outDir = absPath // default: write .dvc files alongside source data
				}
				dvcKept := 0
				dvcOpts := &manifest.DVCGenerateOptions{OnSkip: func(string) { dvcKept++ }}

				// Retrieve the completed manifest to generate .dvc files from it.
				// The pipeline exposes the finalized manifest via GetManifest().
				if m := pipe.GetManifest(); m != nil {
					n, dvcErr := m.GenerateDVCFiles(outDir, dvcOpts)
					if dvcErr != nil {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
							"⚠️  DVC file generation failed: %v\n", dvcErr)
						dvcFailed = errors.Join(dvcFailed, fmt.Errorf("--generate-dvc-files failed: %w", dvcErr))
					} else if !quiet {
						termsafe.Printf("📄 DVC files generated: %d .dvc files → %s\n", n, outDir)
						if dvcKept > 0 {
							termsafe.Printf("   %d existing .dvc file(s) kept unchanged (#916)\n", dvcKept)
						}
						termsafe.Println()
					}
				} else {
					if !quiet {
						termsafe.Println("⚠️  DVC file generation skipped: manifest not available")
					}
					dvcFailed = errors.Join(dvcFailed, errors.New("--generate-dvc-files failed: the manifest isn't available"))
				}
			}

			// Record success metrics if enabled
			if metricsCollector != nil {
				transporterName := "basic"
				if transporterType != "" && transporterType != "none" {
					transporterName = transporterType
				}
				metricsCollector.RecordUploadComplete(
					ctx,
					result.UploadID,
					result.TotalBytes,
					result.TotalTime,
					storageClass,
					transporterName,
				)
			}

			// #261: append a metadata-only outcome record to the opt-in upload
			// history (the training corpus). Best-effort — the upload already
			// succeeded, so a telemetry error is a warning, never a failure.
			recordUploadOutcome(cmd, dvcProject, storageClass, region, chunks.compressionLevel, result, pipe.GetManifest())

			// Print newline after progress display (if TUI mode was active)
			if !quiet && term.IsTerminal(int(os.Stdout.Fd())) {
				_, _ = fmt.Fprintln(cmd.OutOrStdout())
			}

			// Print success summary
			if !quiet {
				termsafe.Printf("\n✅ Upload complete!\n\n")
				termsafe.Printf("📊 Summary:\n")
				termsafe.Printf("   Files Uploaded:    %d\n", result.TotalFiles)
				termsafe.Printf("   Total Size:        %.2f GB\n", float64(result.TotalBytes)/(1024*1024*1024))
				if pipe.UsedDirectUpload() {
					// #1310: no shards or chunks were made; each file is an object.
					termsafe.Printf("   Storage:           %s\n", manifest.DirectStorageLabel)
					termsafe.Printf("   Objects Stored:    %d\n", directObjectsStored(pipe.GetManifest(), result))
				} else {
					termsafe.Printf("   Shards Created:    %d\n", shardCount)
				}
				termsafe.Printf("   Duration:          %v\n", result.TotalTime)
				termsafe.Printf("   Average Throughput: %.2f MB/s\n", float64(result.TotalBytes)/(1024*1024)/result.TotalTime.Seconds())
				printLegacyKept(termsafe.Stdout(), result.LegacyKept) // #2312
				termsafe.Printf("\n📍 Location:\n")
				termsafe.Printf("   S3 URL:            s3://%s/%s\n", bucket, prefix)
				// #1300: name the manifest this upload wrote (the encrypted one under --encrypt-manifest).
				termsafe.Printf("   Manifest:          s3://%s/%s\n\n", bucket, finalManifestKey(prefix, result.UploadID, encryptManifest))
				termsafe.Printf("💡 Next steps:\n")
				for _, step := range uploadNextSteps(bucket, prefix, result.UploadID) {
					termsafe.Printf("   • %-18s %s\n", step.label, step.command)
				}
			}

			setJSONResult()
			// #1766: the files it left out, and #2213: a DVC step that failed.
			// Either exits 1, with the upload stored.
			return uploadOutcome(cmd.ErrOrStderr(), result, bucket, prefix, dvcFailed)
		},
	}
	// #1279: with --json, stdout is one result object and the run's own
	// output goes to stderr.
	runUpload := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !jsonOut {
			return runUpload(cmd, args)
		}
		return runWithJSONResult(cmd, &jsonRes, func() error { return runUpload(cmd, args) })
	}

	// #1044: DESTINATION (s3://bucket/prefix) always named the bucket, and the
	// --bucket variable was shadowed by it, so the flag did nothing. Deprecated;
	// one that disagrees with DESTINATION is a usage error.
	cmd.Flags().StringP("bucket", "b", "", "Deprecated: give the bucket in DESTINATION (s3://bucket/prefix)")
	_ = cmd.Flags().MarkDeprecated("bucket", "give the bucket in DESTINATION (s3://bucket/prefix)")
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().StringVar(&storageClass, "storage-class", "STANDARD", "S3 storage class (STANDARD, INTELLIGENT_TIERING, GLACIER, etc.)")
	cmd.Flags().Bool("tag-chunks", false, tagChunksFlagHelp) // #1077: opt-in

	// Issue #32: Automatic storage tier selection based on file access time
	cmd.Flags().Bool("auto-tier", false, "Store each chunk (each file, in direct mode) in a class chosen from its files' last access: STANDARD, STANDARD_IA, GLACIER or DEEP_ARCHIVE. Asks for confirmation unless --yes or --tier-max STANDARD_IA; with neither and no terminal to ask on, it refuses (exit 2)")
	cmd.Flags().Int("tier-hot-days", 30, "Days since access to consider 'hot' (STANDARD)")
	cmd.Flags().Int("tier-cold-days", 90, "Days since access to consider 'cold' (GLACIER)")
	cmd.Flags().Int("tier-archive-days", 180, "Days since access to consider 'archive' (DEEP_ARCHIVE)")

	// Issue #168: Limit maximum tier selection
	cmd.Flags().String("tier-max", "", "Maximum storage tier (STANDARD, STANDARD_IA, GLACIER, DEEP_ARCHIVE) - prevents automatic selection of more restrictive tiers")

	// Issue #164: Tier chunking strategy (opt-in tier-aware chunking)
	cmd.Flags().String("tier-strategy", "youngest-file", tierStrategyHelp())

	cmd.Flags().IntVar(&shardCount, "shard-count", 0, "Shards for parallel uploads: 0 auto-selects 4-32 (falls back to 8), or set 1-32 manually")
	// #316: the default is round-robin because that is what CargoShip has always
	// done. It was previously labelled "hash" while the code did chunkID % count,
	// so the advertised default named a strategy that was never implemented.
	// "hash" now genuinely hashes chunk contents; changing the default would
	// silently redistribute every user's shards, so it stays opt-in.
	cmd.Flags().StringVar(&shardStrategy, "shard-strategy", pipeline.ShardStrategyRoundRobin,
		"Shard distribution strategy (round-robin, hash, size, type, directory)")
	cmd.Flags().IntVar(&compressionLevel, "compression-level", 0, compressionLevelFlagHelp) // #1254
	// #436: frame the compressed chunk stream for random-access single-file
	// restore. 0 disables it (a single zstd frame per chunk, the pre-2.1 layout).
	cmd.Flags().StringVar(&frameSize, "frame-size", "16MiB",
		"Cut compressed chunks into random-access zstd frames every N bytes (e.g. 16MiB, 64MB; at least 64KiB); 0 disables framing")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "Disable progress display")
	cmd.Flags().BoolVar(&jsonOut, "json", false, uploadJSONFlagHelp) // #1279
	// #316: --interactive has never had an implementation on the live upload
	// path — the TUI it refers to (pkg/pipeline/progress.go) is only reachable
	// from the ShardCoordinator subsystem, which has no production caller (#325).
	// It stays accepted so existing scripts don't break. #1044: deprecated rather
	// than hidden, so passing it says it does nothing instead of silently
	// ignoring it. Undeprecate when real per-shard progress lands.
	cmd.Flags().Bool("interactive", false, "Enable interactive TUI mode with per-shard progress (Issue #112)")
	_ = cmd.Flags().MarkDeprecated("interactive", "it has no effect: per-shard interactive progress isn't implemented (#112)")

	// v0.6.2: Advanced transporter flags. #1044: staging and adaptive uploaded
	// through the embedded basic transporter while starting stager goroutines, so
	// they were basic under another name; they are now deprecated aliases of it.
	cmd.Flags().StringVar(&transporterType, "transporter", string(pipeline.TransporterBasic),
		"S3 transporter type: basic, optimized, none (staging and adaptive are deprecated aliases of basic)")
	cmd.Flags().BoolVar(&enableOptimization, "optimization", true, "Pace each chunk upload with a BBR-fed congestion pacer that backs off on S3 503 SlowDown (--congestion-control picks the algorithm)")
	cmd.Flags().StringVar(&congestionControl, "congestion-control", "auto", "TCP congestion control for S3 sockets (Linux): bbr, cubic, or auto (bbr when the kernel allows it, else the kernel default)")
	cmd.Flags().Bool("disable-staging", false, "Deprecated: has no effect")
	_ = cmd.Flags().MarkDeprecated("disable-staging", "it has no effect: no transporter stages uploads (#1044); use --memory-limit to bound memory")

	// Issue #155: Observability flags
	cmd.Flags().BoolVar(&enableTracing, "tracing", false, "Enable distributed tracing")
	// #2316: the --tracing-* flags apply only with --tracing.
	cmd.Flags().StringVar(&tracingExporter, "tracing-exporter", "stdout", "Tracing exporter, with --tracing: stdout, otlp, none")
	cmd.Flags().StringVar(&tracingEndpoint, "tracing-endpoint", "", "Tracing endpoint URL, with --tracing (required for the otlp exporter)")
	cmd.Flags().Float64Var(&tracingSampleRate, "tracing-sample-rate", 1.0, "Trace sampling rate, with --tracing (0.0-1.0; 1.0 = 100%)")
	cmd.Flags().StringVar(&prometheusAddr, "prometheus-addr", "", "Prometheus metrics HTTP address (e.g., localhost:9090); a non-loopback address needs --allow-public-observability")

	// Issue #163: Encryption flags
	cmd.Flags().StringVar(&kmsKeyID, "kms-key-id", "", "AWS KMS key ID or ARN for encryption (data chunks encrypted with SSE-KMS)")
	cmd.Flags().BoolVar(&encryptManifest, "encrypt-manifest", false, "Encrypt manifest with KMS envelope encryption (requires --kms-key-id)")

	// Issue #520: writer isolation (fleet). Keys go under writers/<id>/ so agents
	// sharing one bucket/prefix never collide; empty keeps the single-writer layout.
	cmd.Flags().StringVar(&writerID, "writer-id", "", "Writer identity for fleet isolation: objects go under writers/<id>/. 'auto' derives a stable per-host id; empty = single-writer layout. "+
		"Default: CARGOSHIP_WRITER_ID, else empty; an empty --writer-id with it set is refused")

	// Issue #108: Deduplication flag
	cmd.Flags().Bool("enable-dedup", false, "Enable cross-shard file deduplication: a file whose content another file in the upload has is stored once")
	cmd.Flags().Bool("no-file-checksums", false, "Disable per-file content checksums (faster uploads, but 'verify --deep' can't confirm per-file integrity, "+
		"and a resume takes a stored file as unchanged on its size and modification time alone)")

	// Issue #119: Resume configuration
	cmd.Flags().BoolVar(&forceRestart, "force-restart", false, "Ignore saved state and start fresh upload (bypasses resume detection; not with --resume)")
	cmd.Flags().BoolVar(&resumeFlag, "resume", false, "Resume an interrupted upload of this source→destination without prompting (skips already-uploaded chunks)")

	// Issue #168: Skip confirmation prompts (for automation)
	cmd.Flags().BoolVarP(&skipConfirmation, "yes", "y", false, "Skip confirmation prompts (auto-accept warnings)")

	// Issue #529: access-control posture preflight
	cmd.Flags().Bool("check-access", false, "Report the target bucket's access-control posture before uploading (see the 'access-check' command)")
	cmd.Flags().String("fail-on", "none", "With --check-access, abort if the worst finding is at least this severe: none, unknown, warn, critical (warn/critical do NOT trip on checks that couldn't be evaluated — use 'unknown' to also fail when a check was denied)")

	// Issue #166: Direct upload optimization (fast path for small files)
	cmd.Flags().Bool("direct-upload", false, "Store each file as its own object, without archiving or compression. Unset: chosen automatically for small trees, and an incremental keeps its dataset's mode; --direct-upload=false: never, pack every file into chunks")
	cmd.Flags().Bool("force-direct-upload", false, "Force direct upload regardless of thresholds (for benchmarking)")
	cmd.Flags().Int("direct-upload-threshold-mb", 500, "Max total size in MB for automatic direct upload; 0 turns automatic direct upload off")
	cmd.Flags().Int("direct-upload-workers", 256, "Worker count for direct upload; 0 means the default")

	// Issue #179: Incremental sync flags
	cmd.Flags().BoolVar(&incrementalMode, "incremental", false, "Enable incremental sync: only upload new or changed files")
	cmd.Flags().StringVar(&prevManifest, "prev-manifest", "", "Path to previous manifest JSON (or .json.gz) for incremental sync")
	addTrustPlaintextManifestFlag(cmd, &trustPlaintext) // #1652: for the version chain --incremental builds on
	addTrustManifestKeyFlag(cmd, &trustKeys)            // #2363: and an encrypted version of it
	cmd.Flags().BoolVar(&allowMixedRoots, "allow-mixed-roots", false,
		"With --incremental, record a version of another directory than --prev-manifest's upload, or one on a chain that "+
			"already has two source roots (#1827): the chain then has two source roots, which restore refuses without "+
			"--allow-mixed-roots, and a file the new version replaced stays in it. A resume applies the flag the upload "+
			"was run with")
	// #2483 review, I1: sync's cap (#1639), on the one version of upload
	// --incremental that leaves files out of the dataset.
	cmd.Flags().IntVar(&maxDeletePercent, "max-delete-percent", manifest.DefaultMaxDeletePercent,
		"With --incremental, refuse a full version stored in place of a version built on a chain with a version held "+
			"rooted (#2141) that leaves out more than this share (1-100) of the dataset's files. It is also the largest "+
			"share of the files a run may leave out because they vanished, were replaced or changed while it read them "+
			"(50 without the flag). 100 turns these caps off")

	// Issue #180: DVC .dvc file generation
	cmd.Flags().BoolVar(&generateDVCFiles, "generate-dvc-files", false, "Generate DVC sidecar .dvc files after upload; if that fails, the upload is kept and it exits 1")
	cmd.Flags().String("dvc-cache-dir", "", "Has no effect (deprecated)")
	_ = cmd.Flags().MarkDeprecated("dvc-cache-dir", dvcCacheDirDeprecation)
	cmd.Flags().StringVar(&dvcOutputDir, "dvc-output-dir", "", "Directory to write .dvc files (default: source directory); only with --generate-dvc-files")

	// Issue #183: DVC budget integration
	cmd.Flags().StringVar(&dvcProject, "project", "", "Project ID for cost tracking (e.g. 'dvc_cache' for DVC remotes)")
	cmd.Flags().BoolVar(&ignoreBudget, "ignore-budget", false, "Skip the pre-upload budget/volume cap check, including the refusal when the budget store can't be loaded (#629, #1078)")
	cmd.Flags().StringArrayVar(&uploadTags, "tag", nil, "Cost-record tag in key=value format, repeatable; has no effect without --project (e.g. --tag dvc_cache=true --tag env=prod)")

	// Issue #185: DVC pipeline metadata extraction
	cmd.Flags().StringVar(&dvcStage, "dvc-stage", "", "DVC pipeline stage name to extract provenance from (reads dvc.yaml + dvc.lock); "+
		"before anything is uploaded, a stage dvc.yaml doesn't have exits 2, and a dvc.yaml or dvc.lock that can't be read exits 1")
	cmd.Flags().BoolVar(&includeGitMetadata, "git-metadata", false, "Embed Git repository metadata (commit, branch, tag, remote) in the manifest; "+
		"before anything is uploaded, a source in no git repository with a commit exits 2, and one whose metadata can't be read, "+
		"or with no git installed, exits 1")

	// v0.13.0: DVC stage auto-discovery
	cmd.Flags().BoolVar(&dvcAuto, "dvc-auto", false, "Auto-discover DVC stages from dvc.yaml and annotate each file entry with its stage name; if storing them fails, the upload is kept and it exits 1")

	return cmd
}

// resumeStorageClass returns the storage class a resume of state stores the
// rest of its upload in (#1628): the one the upload started with, as
// `cargoship resume` uses, whatever --storage-class defaults to now.
// storageClass is the class the flags and the config file give, classSet
// whether --storage-class was passed, and autoTier --auto-tier. A
// --storage-class that names another class exits 2, and so does a resume
// that turns --auto-tier on or off: each would store the rest of the upload
// in classes the chunks already stored aren't in. A state saved before the
// settings were recorded (#1011) says nothing of --auto-tier, but an
// --auto-tier upload recorded STANDARD, the flag's default, so one in another
// class wasn't tiered, and --auto-tier on it exits 2 too (#1628 review).
func resumeStorageClass(state *resume.UploadState, storageClass string, classSet, autoTier bool) (string, error) {
	return resumeStorageClassOr(state, storageClass, classSet, autoTier, "or use --force-restart to start a new upload")
}

// resumeStorageClassOr is resumeStorageClass for a command whose refusals name
// restart, how it starts a new upload instead (#1887: create upload has no
// --force-restart). #1786 review round 7: create upload --resume of an upload
// that completed checks the class with it. A --storage-class on a resume of
// an --auto-tier upload exits 2 as well: the tier selector picks each chunk's
// class, so the flag would be taken and not used. upload refuses --auto-tier
// with --storage-class before it gets here; create upload takes no
// --auto-tier, and resumes a tiered upload tiered.
func resumeStorageClassOr(state *resume.UploadState, storageClass string, classSet, autoTier bool, restart string) (string, error) {
	if state.Settings == nil && autoTier && state.StorageClass != "" &&
		!strings.EqualFold(state.StorageClass, string(cargoconfig.StorageClassStandard)) {
		// #1786 review round 6: in words that fit an upload that completed,
		// which completedKept checks too, and one with chunks left to store.
		return "", fmt.Errorf("%w: upload %s was started in %s, so not with --auto-tier, which picks other classes "+
			"for its chunks; resume it without --auto-tier, %s", ErrUsage, state.UploadID, state.StorageClass, restart)
	}
	if state.Settings != nil {
		switch tiered := state.Settings.Tier != nil; {
		case tiered && !autoTier:
			return "", fmt.Errorf("%w: upload %s was started with --auto-tier, which picks each chunk's storage class; "+
				"resume it with --auto-tier, which tiers by the --tier-* settings it started with, or with `cargoship resume %s`, %s",
				ErrUsage, state.UploadID, shellArg(state.UploadID), restart)
		case !tiered && autoTier:
			started := state.StorageClass
			if started == "" {
				started = string(cargoconfig.StorageClassStandard)
			}
			return "", fmt.Errorf("%w: upload %s was started without --auto-tier, and stores its chunks in %s; "+
				"resume it without --auto-tier, %s", ErrUsage, state.UploadID, started, restart)
		case tiered && classSet:
			return "", fmt.Errorf("%w: upload %s was started with --auto-tier, which picks each chunk's storage class, "+
				"so --storage-class %s would not be used; resume it without --storage-class, %s",
				ErrUsage, state.UploadID, storageClass, restart)
		}
	}
	if autoTier || state.StorageClass == "" {
		return storageClass, nil
	}
	if classSet && !strings.EqualFold(storageClass, state.StorageClass) {
		return "", fmt.Errorf("%w: upload %s was started with --storage-class %s, and --storage-class is %s; "+
			"resume it without --storage-class, or with %s, %s",
			ErrUsage, state.UploadID, state.StorageClass, storageClass, state.StorageClass, restart)
	}
	return state.StorageClass, nil
}

// tierSettings are the --tier-* settings an --auto-tier upload tiers by.
type tierSettings struct {
	hotDays, coldDays, archiveDays int
	max                            types.StorageClass // "" is no cap
	strategy                       string             // --tier-strategy
}

// resumeTierSettings returns the --tier-* settings an --auto-tier resume of
// state tiers the rest of its upload by (#1628): the ones the upload started
// with, as `cargoship resume` uses, whatever the flags default to now. tiers
// are the flags' values, and changed reports whether a flag was passed. A
// passed flag with another value exits 2: the rest of the upload would be
// tiered, or chunked, unlike the chunks already stored. A state that records
// no tier selector keeps tiers: an upload started without --auto-tier, which
// resumeStorageClass refuses, or one saved before the settings were recorded
// (#1011), which says nothing of them.
func resumeTierSettings(state *resume.UploadState, tiers tierSettings, changed func(flag string) bool) (tierSettings, error) {
	return resumeTierSettingsOr(state, tiers, changed, "or use --force-restart to start a new upload")
}

// resumeTierSettingsOr is resumeTierSettings for a command whose refusals
// name restart as the way to start a new upload instead (#1895 review round
// 2, keptOnResume).
func resumeTierSettingsOr(state *resume.UploadState, tiers tierSettings, changed func(flag string) bool,
	restart string) (tierSettings, error) {
	if state.Settings == nil || state.Settings.Tier == nil {
		return tiers, nil
	}
	t := state.Settings.Tier
	started := tierSettings{hotDays: t.HotDays, coldDays: t.ColdDays, archiveDays: t.ArchiveDays,
		max: types.StorageClass(t.MaxTier), strategy: state.Settings.TierChunkingStrategy}
	if started.strategy != "tier-aware" {
		started.strategy = "youngest-file" // the pipeline reads anything else, "" too, as youngest-file
	}
	for _, f := range []struct{ flag, was, is string }{
		{"tier-hot-days", fmt.Sprint(started.hotDays), fmt.Sprint(tiers.hotDays)},
		{"tier-cold-days", fmt.Sprint(started.coldDays), fmt.Sprint(tiers.coldDays)},
		{"tier-archive-days", fmt.Sprint(started.archiveDays), fmt.Sprint(tiers.archiveDays)},
		{"tier-max", string(started.max), string(tiers.max)},
		{"tier-strategy", started.strategy, tiers.strategy},
	} {
		if !changed(f.flag) || f.was == f.is {
			continue
		}
		was, is, keep := "with --"+f.flag+" "+f.was, f.is, ", or with "+f.was
		if f.was == "" {
			was, keep = "without --"+f.flag, ""
		}
		if is == "" {
			is = "empty"
		}
		return tierSettings{}, fmt.Errorf("%w: upload %s was started %s, and --%s is %s; resume it without --%s%s, "+
			"%s", ErrUsage, state.UploadID, was, f.flag, is, f.flag, keep, restart)
	}
	return started, nil
}

// resumeAsked is what the flags of an `upload --resume` ask for, or those of
// a `create upload --resume` (by).
type resumeAsked struct {
	// by is resumeByCreate for `create upload --resume` (#1887), "" for
	// upload. create upload has no --force-restart, names the shard count
	// --shards, and resumes the version an upload started as from its state's
	// settings (#1740), with no --incremental to check.
	by           string
	encryption   encryptionFlags
	storageClass string // --storage-class, or the config file's default
	autoTier     bool
	tiers        tierSettings
	changed      func(flag string) bool // whether the flag was passed
	// directUpload, forceDirectUpload and noDirectUpload are --direct-upload,
	// --force-direct-upload and --direct-upload=false.
	directUpload, forceDirectUpload, noDirectUpload bool
	chunkFlags                                      []string           // the chunk-shaping flags passed
	shardCount                                      int                // --shard-count, 0 for automatic
	incremental                                     bool               // --incremental
	prev                                            *manifest.Manifest // --prev-manifest, read; nil without --incremental
	project                                         string             // --project
	tags                                            map[string]string  // --tag, parsed

	// chunkSizeMB is create upload's --chunk-size-mb, 0 for adaptive; upload
	// has none. noLocalState is create upload's resume of an upload it found
	// by its partial manifest alone, whose state records no chunk size (#1968).
	chunkSizeMB  int
	noLocalState bool

	// store is upload's --tag-chunks, --enable-dedup and --no-file-checksums
	// (#2313). create upload takes none of them, and resumes with the state's
	// (pipeline.ApplyUploadSettings).
	store storeSettings
	// chunks is upload's --compression-level, --shard-strategy and
	// --frame-size (#2386). create upload takes none of them either.
	chunks chunkSettings
}

// storeSettings are the settings of how an upload stores its files that a
// resume keeps (#2313): --tag-chunks, --enable-dedup, and per-file checksums,
// which --no-file-checksums turns off.
type storeSettings struct {
	tagChunks, dedup, fileChecksums bool
}

// chunkSettings are the settings of how an upload writes its chunks that a
// resume keeps (#2386): --compression-level, --shard-strategy and
// --frame-size.
type chunkSettings struct {
	compressionLevel int    // 0 is content-aware
	shardStrategy    string // never empty: round-robin is the pipeline's for none
	frameSize        int64  // in bytes, 0 for no frame index
}

// resumeKept is what a resume keeps from the upload it continues.
type resumeKept struct {
	kmsKeyID        string
	encryptManifest bool
	storageClass    string
	tiers           tierSettings
	mode            string // the transfer mode, "" when the state records none
	shardCount      int
	project         string            // the project its cost is recorded under
	tags            map[string]string // the --tag values recorded with it
	chunkSizeMB     int               // the fixed chunk size, 0 for adaptive (#1968)
	store           storeSettings     // how it stores its files (#2313)
	chunks          chunkSettings     // how it writes its chunks (#2386)
}

// restart is how the command of a resume asked of starts a new upload instead,
// for its refusals: upload's --force-restart, or a run without --resume for
// create upload, which has none (#1624, #1887).
func (a resumeAsked) restart() string {
	if a.by == resumeByCreate {
		return "or run it without --resume to start a new upload"
	}
	return "or use --force-restart to start a new upload"
}

// shardFlag is the shard-count flag of the command of a resume asked of.
func (a resumeAsked) shardFlag() string {
	if a.by == resumeByCreate {
		return "--shards"
	}
	return "--shard-count"
}

// keptOnResume returns what a resume of state keeps from the upload it
// continues, asked being its flags: the encryption (#913, #1527), the storage
// class and --tier-* settings (#1628), the transfer mode (#1282), the shard
// count (#1439) and the version (#1623) the upload started with. Flags that
// ask for others exit 2. upload settles this once the resume is decided: with
// --resume before anything else, and in a terminal after a "yes", so a "no"
// starts a new upload whatever the flags (#1628 review). create upload
// settles it once it has found the upload it resumes (#1887).
func keptOnResume(state *resume.UploadState, asked resumeAsked) (resumeKept, error) {
	var k resumeKept
	var err error
	restart := asked.restart()
	if k.kmsKeyID, k.encryptManifest, err = resumeEncryptionOr(state, asked.encryption, restart); err != nil {
		return resumeKept{}, err
	}
	if k.storageClass, err = resumeStorageClassOr(state, asked.storageClass, asked.changed("storage-class"), asked.autoTier, restart); err != nil {
		return resumeKept{}, err
	}
	if k.tiers, err = resumeTierSettingsOr(state, asked.tiers, asked.changed, restart); err != nil {
		return resumeKept{}, err
	}
	if k.mode, err = resumeTransferModeOr(state, asked.directUpload, asked.forceDirectUpload, asked.noDirectUpload,
		restart); err != nil {
		return resumeKept{}, err
	}
	if k.mode == resume.TransferModeDirect && len(asked.chunkFlags) > 0 { // #1461
		return resumeKept{}, directChunkFlagsErrorOr(state.UploadID, asked.chunkFlags, restart)
	}
	if k.shardCount, err = resumeShardCount(state, asked.shardCount, asked.shardFlag(), restart); err != nil {
		return resumeKept{}, err
	}
	// #1968: and packs the files it hasn't stored as it did, so the chunks it
	// stored are found.
	if k.chunkSizeMB, err = resumeChunkSize(state, asked.chunkSizeMB, asked.changed("chunk-size-mb"), !asked.noLocalState,
		restart); err != nil {
		return resumeKept{}, err
	}
	// #1896: and under the project it started under. #1957 review round 3:
	// with the --tag values it started with.
	if k.project, err = resumeProject(state, asked.project, asked.changed("project"), restart); err != nil {
		return resumeKept{}, err
	}
	if k.tags, err = resumeTags(state, asked.tags, asked.changed("tag"), restart); err != nil {
		return resumeKept{}, err
	}
	// #1623: and as the version it started as. create upload resumes it so
	// from the state's settings (#1740), and takes no --incremental. #2313:
	// nor --tag-chunks, --enable-dedup or --no-file-checksums, and resumes
	// with the state's; #2386: and so for --compression-level,
	// --shard-strategy and --frame-size.
	if asked.by == resumeByCreate {
		return k, nil
	}
	if k.store, err = resumeStoreSettings(state, asked.store, asked.changed, restart); err != nil {
		return resumeKept{}, err
	}
	if k.chunks, err = resumeChunkSettings(state, asked.chunks, asked.changed, restart); err != nil {
		return resumeKept{}, err
	}
	if err := resumeIncremental(state, asked.incremental, asked.prev); err != nil {
		return resumeKept{}, err
	}
	return k, nil
}

// resumeStoreSettings returns the --tag-chunks, --enable-dedup and per-file
// checksum settings an `upload --resume` of state stores the rest of its
// upload with (#2313): the ones the upload started with, which its state
// records, as `cargoship resume` and `create upload --resume` take them
// (pipeline.ApplyUploadSettings). It took its flags', so a resume without
// --tag-chunks of a --tag-chunks upload stored the rest of its chunks
// untagged, and a lifecycle rule never moved them, without a word. asked are
// the flags' values, and changed reports whether a flag was passed. A passed
// flag that asks for another value exits 2, --tag-chunks=false and the like
// too, as --encrypt-manifest=false does: the rest of the upload would be
// stored unlike what is stored. A state saved before the settings were
// recorded (#1011) says nothing of them, so the flags' are taken.
func resumeStoreSettings(state *resume.UploadState, asked storeSettings, changed func(flag string) bool,
	restart string) (storeSettings, error) {
	s := state.Settings
	if s == nil {
		return asked, nil
	}
	started := storeSettings{tagChunks: s.TagChunks, dedup: s.EnableDeduplication, fileChecksums: s.FileChecksums}
	for _, f := range []struct {
		flag    string
		was, is bool // the flag's value: --no-file-checksums is per-file checksums off
		// on and off say why the other value is refused, for an upload started
		// with the flag and without it; then is a way on from off's refusal.
		on, off, then string
	}{
		{"tag-chunks", started.tagChunks, asked.tagChunks,
			"would store the rest of it without the lifecycle tag, which a lifecycle rule moves its chunks by",
			"so the chunks it stored carry no lifecycle tag, and --tag-chunks would tag only the rest",
			". Once it completes, `cargoship lifecycle tag-existing` tags all of it"},
		{"enable-dedup", started.dedup, asked.dedup,
			"would store the rest of it without deduplication",
			"so the files it stored weren't deduplicated, and --enable-dedup would deduplicate only the rest", ""},
		{"no-file-checksums", !started.fileChecksums, !asked.fileChecksums,
			"would record per-file checksums for only the rest of its files",
			"so the files it stored have per-file checksums, and --no-file-checksums would record none for the " +
				"rest, which `verify --deep` then can't confirm", ""},
	} {
		if !changed(f.flag) || f.was == f.is {
			continue
		}
		if f.was {
			return storeSettings{}, fmt.Errorf("%w: upload %s was started with --%s, and --%s=false %s; "+
				"resume it without --%s=false, %s", ErrUsage, state.UploadID, f.flag, f.flag, f.on, f.flag, restart)
		}
		return storeSettings{}, fmt.Errorf("%w: upload %s was started without --%s, %s; resume it without --%s, %s%s",
			ErrUsage, state.UploadID, f.flag, f.off, f.flag, restart, f.then)
	}
	return started, nil
}

// resumeChunkSettings returns the --compression-level, --shard-strategy and
// --frame-size an `upload --resume` of state writes the rest of its chunks
// with (#2386): the ones the upload started with, which its state records, as
// `cargoship resume` and `create upload --resume` take them
// (pipeline.ApplyUploadSettings). It took its flags', so a resume without
// them of a `--compression-level 19 --frame-size 64KiB` upload wrote the rest
// content-aware at 16 MiB frames, and the upload's recorded settings no longer
// described all of its chunks. asked are the flags' values, and changed
// reports whether a flag was passed. A passed flag that asks for another
// value exits 2, as resumeStoreSettings refuses one. A recorded frame size
// below the minimum is the default's (pipeline.ResumeFrameSize, #2100), so
// --frame-size 16MiB asks for no other. A state saved before the settings
// were recorded (#1011) says nothing of them, so the flags' are taken.
func resumeChunkSettings(state *resume.UploadState, asked chunkSettings, changed func(flag string) bool,
	restart string) (chunkSettings, error) {
	s := state.Settings
	if s == nil {
		return asked, nil
	}
	started := chunkSettings{compressionLevel: s.CompressionLevel, shardStrategy: s.ShardStrategy,
		frameSize: pipeline.ResumeFrameSize(state.UploadID, s.FrameSize, nil)}
	if started.shardStrategy == "" {
		started.shardStrategy = pipeline.ShardStrategyRoundRobin
	}
	level := func(n int) string {
		if n == 0 {
			return "--compression-level 0 (content-aware)"
		}
		return fmt.Sprintf("--compression-level %d", n)
	}
	frames := func(n int64) string {
		if n == 0 {
			return "--frame-size 0 (no frame index)"
		}
		return fmt.Sprintf("--frame-size %d (%s)", n, humanize.IBytes(uint64(n)))
	}
	wasFrames := frames(started.frameSize)
	if started.frameSize != s.FrameSize { // #2100
		wasFrames = fmt.Sprintf("a frame size of %d bytes, below the %d KiB minimum, so a resume frames at %s",
			s.FrameSize, pipeline.MinFrameSize>>10, humanize.IBytes(uint64(started.frameSize)))
	}
	for _, f := range []struct {
		flag    string
		differs bool
		was     string // the started value
		keep    string // the flag that asks for it
		is      string // the asked value, as a flag
		what    string // what the asked value would do another way
	}{
		{"compression-level", asked.compressionLevel != started.compressionLevel, level(started.compressionLevel),
			level(started.compressionLevel), level(asked.compressionLevel), "compress the rest of its chunks"},
		{"shard-strategy", asked.shardStrategy != started.shardStrategy, "--shard-strategy " + started.shardStrategy,
			"--shard-strategy " + started.shardStrategy, "--shard-strategy " + asked.shardStrategy,
			"assign the rest of its chunks to its shards"},
		{"frame-size", asked.frameSize != started.frameSize, wasFrames,
			frames(started.frameSize), frames(asked.frameSize), "frame the rest of its chunks"},
	} {
		if !changed(f.flag) || !f.differs {
			continue
		}
		return chunkSettings{}, fmt.Errorf("%w: upload %s was started with %s, and %s would %s unlike those it "+
			"stored; resume it without --%s, or with %s, %s",
			ErrUsage, state.UploadID, f.was, f.is, f.what, f.flag, f.keep, restart)
	}
	return started, nil
}

// resumeProject returns the project a resume of state records the upload's
// cost under, and checks its budget against (#1896): the one the upload was
// started under, which its state records, as `cargoship resume` takes it.
// project is --project, and projectSet whether it was passed. An upload's cost
// is recorded once, whole, by the run that completes it (#991, #1438), so a
// resume under another project, or none, recorded all of it there. A
// --project that names another exits 2. A state that records none can't be
// told apart: an upload started without --project, one a `create upload` or
// a sync cycle saved before it recorded it (#1897), or a ghostship cycle's on
// an agent with no budget store. So the flag's is taken.
func resumeProject(state *resume.UploadState, project string, projectSet bool, restart string) (string, error) {
	if state.Settings == nil || state.Settings.ProjectID == "" {
		return project, nil
	}
	started := state.Settings.ProjectID
	if projectSet && project != started {
		is := project
		if is == "" {
			is = "empty"
		}
		return "", fmt.Errorf("%w: upload %s was started with --project %s, and --project is %s; "+
			"resume it without --project, or with %s, %s", ErrUsage, state.UploadID, started, is, started, restart)
	}
	return started, nil
}

// warnTagsWithoutProject warns on w that tags, the --tag flags, have no effect
// when the run records its cost under no project (#1044).
func warnTagsWithoutProject(w io.Writer, tags []string, project string) {
	if len(tags) > 0 && project == "" {
		_, _ = fmt.Fprintln(w, "⚠️  --tag has no effect without --project: tags label the project's cost "+
			"record, and are not stored in the manifest or on the objects")
	}
}

// recordedProject is the project a run that found state's upload completed
// records it under (recordFoundCompleted): the one the state records, or else
// project, --project's (#1957 review round 4).
func recordedProject(state *resume.UploadState, project string) string {
	if state != nil && state.Settings != nil && state.Settings.ProjectID != "" {
		return state.Settings.ProjectID
	}
	return project
}

// resumeTags returns the --tag values a resume of state records the upload's
// cost with (#1957 review round 3): the ones the upload was started with,
// which its state records, while the state records the project they label,
// as resumeProject keeps the project. tags are the run's --tag values, and
// tagsSet whether --tag was passed. Values that differ exit 2, as another
// --project does: the upload is recorded once, whole, so they would label all
// of it. A state that records no project takes the run's, as resumeProject
// takes its --project.
func resumeTags(state *resume.UploadState, tags map[string]string, tagsSet bool, restart string) (map[string]string, error) {
	if state.Settings == nil || state.Settings.ProjectID == "" {
		return tags, nil
	}
	started := state.Settings.Tags
	if tagsSet && !maps.Equal(tags, started) {
		was, keep := "no --tag", ""
		if len(started) > 0 {
			was = tagFlags(started)
			keep = ", or with " + was
		}
		return nil, fmt.Errorf("%w: upload %s was started with %s, and --tag is %s; resume it without --tag%s, %s",
			ErrUsage, state.UploadID, was, strings.Join(tagPairs(tags), ", "), keep, restart)
	}
	return maps.Clone(started), nil
}

// tagPairs returns tags as "key=value" pairs, sorted.
func tagPairs(tags map[string]string) []string {
	pairs := make([]string, 0, len(tags))
	for k, v := range tags {
		pairs = append(pairs, k+"="+v)
	}
	slices.Sort(pairs)
	return pairs
}

// tagFlags returns tags as the --tag flags that give them: "--tag a=1 --tag b=2".
func tagFlags(tags map[string]string) string {
	return "--tag " + strings.Join(tagPairs(tags), " --tag ")
}

// transporterS3Config is the S3 config the --transporter is built with. It
// carries --storage-class as the transporter's default class (#1000: it was
// omitted, so every chunk on the default staging path was stored STANDARD while
// the manifest, estimate and budget used the requested class).
func transporterS3Config(bucket, kmsKeyID, storageClass string) cargoconfig.S3Config {
	return cargoconfig.S3Config{
		Bucket:             bucket,
		StorageClass:       cargoconfig.StorageClass(storageClass),
		MultipartChunkSize: 64 * 1024 * 1024, // 64MB
		Concurrency:        4,
		KMSKeyID:           kmsKeyID, // Issue #163: KMS encryption
	}
}

// parseS3Destination parses s3://bucket/prefix format
func parseS3Destination(dest string) (bucket, prefix string, err error) {
	if len(dest) < 5 || dest[:5] != "s3://" {
		return "", "", fmt.Errorf("destination must start with s3://")
	}

	pathStr := dest[5:]
	slashIdx := -1
	for i, c := range pathStr {
		if c == '/' {
			slashIdx = i
			break
		}
	}

	if slashIdx == -1 {
		slashIdx = len(pathStr) // just bucket, no prefix
	}
	bucket = pathStr[:slashIdx]
	if bucket == "" {
		// #1309: s3:// and s3:///p name no bucket; they reached S3 as a
		// request with an empty bucket name.
		return "", "", errNoBucket
	}
	if slashIdx < len(pathStr) {
		prefix = pathStr[slashIdx+1:]
	}

	// #1012: one prefix form for every key ("s3://b/p/", "s3://b/p//" and
	// "s3://b/p" are the same location).
	return bucket, manifest.NormalizePrefix(prefix), nil
}

// promptForResume displays upload information and prompts user to resume
// Returns true if user wants to resume, false to start fresh
func promptForResume(state *resume.UploadState) bool {
	// Display upload information
	termsafe.Println("\n📦 Detected interrupted upload:")
	termsafe.Printf("   Upload ID:       %s\n", state.UploadID)
	termsafe.Printf("   Source:          %s\n", state.SourceDir)
	termsafe.Printf("   Destination:     s3://%s/%s\n", state.Bucket, state.Prefix)
	termsafe.Printf("   Progress:        %.1f%% complete\n", state.Progress())
	termsafe.Printf("   Started:         %s ago\n", formatDuration(state.Age()))

	if state.TotalFiles > 0 {
		termsafe.Printf("   Files:           %d / %d completed\n", state.CompletedFiles, state.TotalFiles)
	}

	// Check if terminal is interactive
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		// Non-interactive mode - don't resume by default
		// #1244: name --resume, the flag a cron job needs to continue it.
		termsafe.Println("\n⚠️  Non-interactive terminal detected - skipping resume prompt and starting a fresh upload")
		termsafe.Println("   Use --resume to continue the interrupted upload, or --force-restart to start fresh without this check")
		return false
	}

	// Prompt user
	termsafe.Print("\nResume this upload? [Y/n]: ")
	var response string
	_, err := fmt.Scanln(&response)
	if err != nil {
		// On input error, default to not resuming
		return false
	}

	// Empty or "y" means yes
	return response == "" || response == "y" || response == "Y"
}

// incrementalPlan is what an `upload --incremental` run uploads and where the
// new version sits in its dataset chain.
type incrementalPlan struct {
	files          []string // new or changed files, relative to the source root
	prev           *manifest.Manifest
	prevUploadID   string
	datasetID      string
	versionOrdinal int // after prev's; versionFromHead numbers it after HEAD
	stats          pipeline.IncrementalStats
	// effective is the merged chain the tree was compared with (#1723), nil
	// when it was compared with prev's own files, and fromChain the entries
	// of the files it found unchanged that prev's own files don't hold: the
	// files skipped on the word of the versions before prev (#1805 review
	// round 2).
	effective *manifest.Manifest
	fromChain []manifest.FileEntry
	// full is set for the plan of a full version that continues prev's
	// dataset in place of a version built on it (planFullVersion, #2141):
	// files is every file, and the version builds on nothing.
	full bool
	// notRegular are the entries kept out of files for not being regular
	// files (#1818 review round 3), and fromChainNotRegular those of them
	// whose copy, which stands, a version before prev records. Their entries
	// are in fromChain too, so that copy is checked as a skipped file's is.
	notRegular          []pipeline.NotRegularEntry
	fromChainNotRegular []pipeline.NotRegularEntry
	// excludes are the exclude patterns the scan left out (#2197), so a
	// plan made again against prev's own files leaves them out too.
	excludes []string
	// restoreTemps are the paths of the files kept out of files for their
	// names, those of a stopped restore's temporary files (#2660).
	restoreTemps []string
}

// noteNotRegular names on w the entries an incremental plan kept out of its
// change set for not being regular files (#1818 review round 3), as the scan
// names the entries it skips: one line each for the first
// manifest.MaxNamedSkipped, then a count. A link at a path the previous
// version tracks isn't stored, and that version's copy stands. It returns
// them counted as the JSON result's skipped entries.
func noteNotRegular(w io.Writer, entries []pipeline.NotRegularEntry) skippedEntries {
	var skipped skippedEntries
	for i, e := range entries {
		if e.Mode&os.ModeSymlink != 0 {
			skipped.Symlinks++
		} else {
			skipped.Special++
		}
		if i < manifest.MaxNamedSkipped {
			_, _ = fmt.Fprint(w, e.Note())
		}
	}
	if len(entries) > manifest.MaxNamedSkipped {
		_, _ = fmt.Fprintf(w, "⚠️  %d entries in all are not regular files (symbolic links, FIFOs, sockets or devices): "+
			"none is stored, and where the previous version has a file, its copy stands\n", len(entries))
	}
	return skipped
}

// noteRestoreTemps names on w each of paths, the files a scan left out for
// their names, those of a stopped restore's temporary files (#2660), with
// the line every scan writes for one, and returns how many there are, as the
// JSON result counts them. Each is named, with no cap: a stopped restore
// leaves at most one for each file it was writing.
func noteRestoreTemps(w io.Writer, paths []string) int64 {
	for _, p := range paths {
		_, _ = fmt.Fprint(w, manifest.RestoreTempNote(p))
	}
	return int64(len(paths))
}

// planIncremental compares the source tree at absPath with the previous
// upload's manifest (#179). A scan error fails the plan instead of proceeding
// with a partial change list, which silently missed every change after the
// error (#1002). The new version joins the predecessor's dataset (#521); fetch
// reads chain members for a legacy predecessor with no recorded dataset ID.
// located checks that the predecessor is one the destination holds (#1087).
func planIncremental(ctx context.Context, prevManifestPath, absPath string, fetch manifest.ChainFetcher,
	located func(context.Context, *manifest.Manifest) error) (*incrementalPlan, error) {
	prev, err := loadPrevManifest(prevManifestPath)
	if err != nil {
		return nil, err
	}
	return planIncrementalFrom(ctx, io.Discard, prev, absPath, fetch, located)
}

// refuseMixedRoot refuses `upload --incremental` of the directory absPath
// (the source root, resolved) on prev, a version uploaded from another root
// (#1713). The chain merges files by their whole path, so a version of
// directory B on a version of directory A kept A's files B replaced, and a
// restore wrote A's files under their whole path; the upload exited 0. Its
// rule is the readers', manifest.MixedSourceRoots, so it refuses the chain
// they warn about and restore refuses, and a link to the same directory is
// the same root. Under a rule that allows it, it records the chain anyway,
// with a warning on w. #1827: a resume checks the root too, against
// the version its state names, under the --allow-mixed-roots its upload was
// run with (resumedMixedRootsRule); way says which.
func refuseMixedRoot(w io.Writer, prev *manifest.Manifest, absPath string, rule mixedRootsRule, way incrementalWay) error {
	// absPath as the OS spells it: a Windows UNC root, `\\srv\share`, is
	// one whatever its files (#1833 review).
	here := &manifest.Manifest{UploadID: "this upload", SourcePath: absPath}
	roots := manifest.MixedSourceRoots([]*manifest.Manifest{prev, here})
	if roots == nil {
		return nil
	}
	switch {
	case !rule.allowed && way.resumed == "":
		if one := oneDirectoryNote(prev.SourcePath, absPath); one != "" {
			return fmt.Errorf("%w: --prev-manifest is upload %s, of %s, and this upload is of %s.%s Give the source as "+
				"%s, as upload %s records it, to build on it; --allow-mixed-roots records the chain anyway", ErrUsage,
				prev.UploadID, prev.SourcePath, roots[1].SourcePath, one, prev.SourcePath, prev.UploadID)
		}
		return fmt.Errorf("%w: --prev-manifest is upload %s, of %s, and this upload is of %s: a version of one directory "+
			"built on a version of another keeps the files it replaced, and a restore refuses the chain without "+
			"--allow-mixed-roots (#1713). Upload %s without --incremental to start its own chain, or give the manifest of "+
			"an upload of it; --allow-mixed-roots records the chain anyway", ErrUsage, prev.UploadID, prev.SourcePath,
			roots[1].SourcePath, roots[1].SourcePath)
	case !rule.allowed:
		if one := oneDirectoryNote(prev.SourcePath, absPath); one != "" {
			return fmt.Errorf("%w: upload %s is of %s, and builds on upload %s, of %s, and it was started without "+
				"--allow-mixed-roots.%s %s", ErrUsage, way.resumed, roots[1].SourcePath, prev.UploadID, prev.SourcePath, one,
				way.mixedRootsWay())
		}
		return fmt.Errorf("%w: upload %s is of %s, and builds on upload %s, of %s, and it was started without "+
			"--allow-mixed-roots: a version of one directory built on a version of another keeps the files it replaced, "+
			"and a restore refuses the chain without --allow-mixed-roots (#1713, #1827). %s", ErrUsage, way.resumed,
			roots[1].SourcePath, prev.UploadID, prev.SourcePath, way.mixedRootsWay())
	case rule.unrecorded != "":
		_, _ = fmt.Fprintf(w, "⚠️  This upload, of %s, is recorded as a version of upload %s, of %s: %s. Its chain has two "+
			"source roots: a file this version replaced under the other root stays in the dataset, and restore refuses "+
			"the chain without --allow-mixed-roots\n", roots[1].SourcePath, prev.UploadID, prev.SourcePath, rule.unrecorded)
		return nil
	}
	_, _ = fmt.Fprintf(w, "⚠️  --allow-mixed-roots: this upload, of %s, is recorded as a version of upload %s, of %s. Its chain "+
		"has two source roots: a file this version replaced under the other root stays in the dataset, and restore "+
		"refuses the chain without --allow-mixed-roots\n", roots[1].SourcePath, prev.UploadID, prev.SourcePath)
	return nil
}

// oneDirectoryNote says, of a version's recorded root and the root given,
// when they are spelled the same but for case and name one directory on this
// machine (oneDirectoryButCase), that they do, and why a restore still counts
// two roots; "" when they aren't (#1943). macOS's default volume compares
// names without case, so `upload --incremental` of /Users/a/data on a version
// of /Users/a/Data was refused as a version of one directory built on a
// version of another. A POSIX root is compared with its case (rootOf.same),
// since a reader can't tell the writer's volume from its manifest.
func oneDirectoryNote(recorded, given string) string {
	if !oneDirectoryButCase(recorded, given) {
		return ""
	}
	return " On this machine the two are one directory, on a volume that compares names without case, as macOS's " +
		"default does (#1943). But a version records its root with its case, and a restore compares the roots of a " +
		"chain as recorded, so it would refuse this chain without --allow-mixed-roots."
}

// oneDirectoryButCase reports whether recorded, a root a version or a
// manifest cache entry records, and given, the root given, are spelled the
// same but for case and name one directory on this machine, as on a volume
// that compares names without case (#1943, #1973).
//
// #1943 review round 2: the roots are compared clean, as MixedSourceRoots
// compares them, so a recorded trailing slash still counts (N3). And two
// that name one directory by a link, as a recorded Data renamed to data with
// a link Data -> data left behind on a volume that compares names with case,
// don't (L2): the volume doesn't compare names without case, and advice to
// give Data resolved back to data (ResolveSourceRoot). Nor do two that
// differ by more than case, as the two Unicode forms of an accented name,
// which macOS's default volume takes for one too.
func oneDirectoryButCase(recorded, given string) bool {
	recorded, given = filepath.Clean(recorded), filepath.Clean(given)
	if recorded == given || !strings.EqualFold(recorded, given) {
		return false
	}
	ra, err := filepath.EvalSymlinks(recorded)
	if err != nil {
		return false
	}
	rb, err := filepath.EvalSymlinks(given)
	if err != nil || ra == rb {
		return false
	}
	a, err := os.Stat(ra)
	if err != nil {
		return false
	}
	b, err := os.Stat(rb)
	return err == nil && os.SameFile(a, b)
}

// loadPrevManifest reads --prev-manifest's file. One that records no upload
// ID is no upload's manifest, so no version can build on it: a usage error
// that says so (#1628 review), not a resume refused as building on "upload ".
func loadPrevManifest(path string) (*manifest.Manifest, error) {
	prev, err := manifest.LoadManifestFromFile(path)
	if err != nil {
		return nil, fmt.Errorf("load previous manifest: %w", err)
	}
	if prev.UploadID == "" {
		return nil, fmt.Errorf("%w: --prev-manifest %s records no upload ID, so it isn't an upload's manifest and no "+
			"version can build on it; pass the manifest of the upload to build on", ErrUsage, path)
	}
	return prev, nil
}

// incrementalParentMode is the transfer mode of the dataset an `upload
// --incremental` with plan builds on (#1798 review round 2): its prev's
// (parentTransferMode), or, when prev stores neither, as a version of
// deletions only, that of its chain merged. That is plan.effective, when the
// tree was compared with it (#1723); otherwise fetch reads the chain (#1854:
// it read the chain again when the plan had already merged it). It is ""
// when the chain can't be read either, and the upload then chooses from the
// tree, as before.
func incrementalParentMode(ctx context.Context, plan *incrementalPlan, fetch manifest.ChainFetcher) string {
	if plan == nil || plan.prev == nil {
		return ""
	}
	if mode := parentTransferMode(plan.prev); mode != "" {
		return mode
	}
	effective := plan.effective
	if effective == nil {
		var err error
		if effective, err = manifest.ResolveEffective(ctx, plan.prev, fetch); err != nil {
			return ""
		}
	}
	return parentTransferMode(effective)
}

// planIncrementalFrom is planIncremental with --prev-manifest already read,
// so a resume checks the same manifest the plan diffs against (#1623 review).
//
// #1723: the tree is compared with the files of prev's whole chain, merged as
// restore merges them (pipeline.NewChainIncrementalScanner), with fetch
// reading the versions before prev. An incremental version records only what
// changed in it, so against prev's own files a file unchanged since an earlier
// version was taken for a new one and uploaded again. When fetch can't read
// the chain, the tree is compared with prev's own files, with a warning on w:
// that uploads more than the change set, and loses nothing. The version
// judgment after the plan refuses a chain that can't be read, once the scan
// finds changes. A file skipped on the word of a version before prev is
// skipped only once trustChainPlan checks that version (#1805 review round
// 2).
func planIncrementalFrom(ctx context.Context, w io.Writer, prev *manifest.Manifest, absPath string,
	fetch manifest.ChainFetcher, located func(context.Context, *manifest.Manifest) error) (*incrementalPlan, error) {
	return planIncrementalExcluding(ctx, w, prev, absPath, nil, fetch, located)
}

// planIncrementalExcluding is planIncrementalFrom leaving out of the plan
// what excludes, a sync's exclude patterns, match, as the sync's scan does
// (#2197). A resume of a sync plans with them (replanResume); `upload` takes
// no --exclude.
func planIncrementalExcluding(ctx context.Context, w io.Writer, prev *manifest.Manifest, absPath string,
	excludes []string, fetch manifest.ChainFetcher, located func(context.Context, *manifest.Manifest) error) (*incrementalPlan, error) {
	if err := located(ctx, prev); err != nil {
		return nil, err
	}
	sc, err := pipeline.NewChainIncrementalScanner(ctx, prev, fetch, "")
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, fmt.Errorf("read the versions upload %s builds on: %w", prev.UploadID, cerr)
		}
		_, _ = fmt.Fprintf(w, "⚠️  %v. Comparing with the files upload %s itself records instead, so a file unchanged since "+
			"an earlier version is uploaded again\n", err, prev.UploadID)
		return planOwnFiles(ctx, prev, absPath, excludes, fetch)
	}
	return planWith(ctx, sc, prev, absPath, excludes, fetch, true)
}

// planOwnFiles is planIncrementalFrom comparing the tree with prev's own
// files, as before #1723.
func planOwnFiles(ctx context.Context, prev *manifest.Manifest, absPath string, excludes []string,
	fetch manifest.ChainFetcher) (*incrementalPlan, error) {
	sc, err := pipeline.NewIncrementalScanner(prev, "")
	if err != nil {
		return nil, fmt.Errorf("create incremental scanner: %w", err)
	}
	return planWith(ctx, sc, prev, absPath, excludes, fetch, false)
}

// planWith is the plan of an upload built on prev, with sc comparing the tree
// at absPath, leaving out what excludes match (#2197); chained says sc
// compares with prev's merged chain.
func planWith(ctx context.Context, sc *pipeline.IncrementalScanner, prev *manifest.Manifest, absPath string,
	excludes []string, fetch manifest.ChainFetcher, chained bool) (*incrementalPlan, error) {
	sc.Exclude(excludes)
	files, err := sc.FilterFiles(absPath)
	if err != nil {
		return nil, fmt.Errorf("incremental scan of %s failed, so the change set is incomplete; nothing was uploaded: %w", absPath, err)
	}
	datasetID, ordinal := manifest.NextVersion(ctx, prev, fetch)
	plan := &incrementalPlan{
		files:          files,
		prev:           prev,
		prevUploadID:   prev.UploadID,
		datasetID:      datasetID,
		versionOrdinal: ordinal,
		stats:          sc.Stats(),
		notRegular:     sc.NotRegular(),
		excludes:       excludes,
		restoreTemps:   sc.RestoreTemps(),
	}
	if chained {
		plan.effective = sc.Previous()
		own := make(map[string]bool, len(prev.Files))
		for _, f := range prev.Files {
			own[f.Path+"\x00"+f.S3Key] = true
		}
		for _, f := range sc.Skipped() {
			if !own[f.Path+"\x00"+f.S3Key] {
				plan.fromChain = append(plan.fromChain, f)
			}
		}
		// #1818 review round 3: a path kept out for not being a regular file
		// stands on its previous copy, which the note says. When a version
		// before prev records that copy, it's checked too: the new version
		// can't store the path, so with the copy's object gone no stored copy
		// would remain.
		for _, e := range plan.notRegular {
			if e.Tracked && !own[e.Previous.Path+"\x00"+e.Previous.S3Key] {
				plan.fromChain = append(plan.fromChain, e.Previous)
				plan.fromChainNotRegular = append(plan.fromChainNotRegular, e)
			}
		}
	}
	return plan, nil
}

// trustChainPlan returns plan when it skipped no file on the word of the
// versions before prev, or when confirm finds those versions as a read needs
// them (#1805 review round 2). Otherwise it returns the plan against prev's
// own files, with a warning on w: it uploads those files again, as before
// #1723, and loses nothing. #1746's check covers prev's own data objects
// only, and the chain was judged only once the scan found changes, so a file
// whose object an interrupted delete removed was recorded as unchanged, and a
// run with no changes exited 0 on a chain a restore refuses. A cancelled ctx
// is returned, not taken for a failed check, and so is confirm's refusal of a
// chain with a version held rooted (*rootedChainError, #2132).
func trustChainPlan(ctx context.Context, w io.Writer, plan *incrementalPlan, absPath string, fetch manifest.ChainFetcher,
	confirm func(context.Context, *incrementalPlan) error) (*incrementalPlan, error) {
	if len(plan.fromChain) == 0 {
		return plan, nil
	}
	err := confirm(ctx, plan)
	if err == nil {
		return plan, nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return nil, fmt.Errorf("check the versions upload %s builds on: %w", plan.prevUploadID, cerr)
	}
	// #2139 review of 7f3f385a, L1: a chain with a version held rooted is
	// refused, whatever the plan; the fallback printed the refusal as a
	// warning that its files are uploaded again, before the refusal itself.
	if errors.As(err, new(*rootedChainError)) {
		return nil, err
	}
	_, _ = fmt.Fprint(w, chainFallbackWarning(plan, err))
	return planOwnFiles(ctx, plan.prev, absPath, plan.excludes, fetch)
}

// maxNamedLostPaths is how many paths a warning or a refusal names of those
// no stored copy of remains (namedLostPaths).
const maxNamedLostPaths = 5

// chainFallbackWarning is the line trustChainPlan prints when confirm refuses
// plan's files from the chain with err. The files it skipped are uploaded
// again. A path that is no longer a regular file can't be (#1818 review round
// 3), so one whose copy chainSkipsStored found isn't stored is named: no
// stored copy of it remains. #1818 review round 4, N3: the lead counts and
// names regular files only, and leaves those paths to the clause that names
// them. It blamed the regular files for a link's copy, and counted that
// copy's object as one more file's.
func chainFallbackWarning(plan *incrementalPlan, err error) string {
	id := plan.prevUploadID
	var missing *chainObjectsMissingError
	errors.As(err, &missing)
	links := make(map[string]bool, len(plan.fromChainNotRegular))
	var lost []string
	for _, e := range plan.fromChainNotRegular {
		links[e.Previous.Path] = true
		if missing != nil && missing.lacks(e.Previous.Path) {
			lost = append(lost, e.Path)
		}
	}
	why := err // what is wrong with the regular files' objects, or nil
	if missing != nil {
		if rest := missing.without(links); rest != nil {
			why = rest
		} else {
			why = nil
		}
	}
	var b strings.Builder
	switch regular := len(plan.fromChain) - len(plan.fromChainNotRegular); {
	case regular > 0 && why != nil:
		_, _ = fmt.Fprintf(&b, "⚠️  %d file(s) are unchanged since a version before upload %s, and %v. Comparing with the "+
			"files upload %s itself records instead, so they are uploaded again", regular, id, why, id)
	case regular > 0:
		_, _ = fmt.Fprintf(&b, "⚠️  %d file(s) are unchanged since a version before upload %s, and their data objects are "+
			"stored, but a copy the chain records of a path kept out for not being a regular file isn't. Comparing with "+
			"the files upload %s itself records instead, so they are uploaded again", regular, id, id)
	default:
		_, _ = fmt.Fprintf(&b, "⚠️  A version before upload %s records the copy of %d path(s) kept out for not being "+
			"regular files, and %v. Comparing with the files upload %s itself records instead", id, len(plan.fromChainNotRegular), err, id)
	}
	if len(lost) > 0 {
		_, _ = fmt.Fprintf(&b, ". %d path(s) are no longer regular files and can't be uploaded again; the copy a version "+
			"before upload %s recorded for each isn't stored, so no stored copy of them remains: %s", len(lost), id,
			namedLostPaths(lost))
	}
	b.WriteString("\n")
	return b.String()
}

// versionFromHead returns the dataset and version number of the version plan
// uploads (#1562): the number after the dataset's HEAD among the manifests
// list returns, as sync numbers its versions (#1453). plan's number is the
// one after --prev-manifest's, so with an older version as --prev-manifest
// it repeated a number the dataset already held, a fork. The new version
// still builds on the version --prev-manifest names, and a warning says so.
// When the destination can't be listed (a write-only role) plan's number
// stands, with a warning.
//
// heads are what the new version is held to besides --prev-manifest, for
// its encryption (refuseHeadDowngrade, #1652 review).
func versionFromHead(ctx context.Context, warn io.Writer, plan *incrementalPlan,
	list func(context.Context) ([]*manifest.Manifest, error)) (datasetID string, ordinal int, heads datasetHeads) {
	all, err := list(ctx)
	var unreadable *manifest.UnreadableManifestsError
	switch {
	case errors.As(err, &unreadable):
		// The rest were read; one of these could be a newer version.
		for _, u := range unreadable.Manifests {
			if u.UploadID != plan.prevUploadID {
				heads.unread = append(heads.unread, u)
			}
		}
		// #3166 review round 10: one the format floor refuses is
		// refuseFloorUnread's refusal, not a warning.
		if !slices.ContainsFunc(heads.unread, func(u manifest.UnreadableManifest) bool { return floor.Refused(u.Err) }) {
			_, _ = fmt.Fprintf(warn, "⚠️  %d manifest(s) under the destination can't be read, so this version's number "+
				"may repeat one of theirs: %v\n", len(unreadable.Manifests), err)
		}
	case err != nil:
		_, _ = fmt.Fprintf(warn, "⚠️  the destination's versions can't be listed (%v), so this upload is numbered %d, "+
			"after --prev-manifest's; that repeats a number if the dataset has a newer version\n", err, plan.versionOrdinal)
		return plan.datasetID, plan.versionOrdinal, datasetHeads{}
	}
	id, next, ok := manifest.NextFullVersion(ctx, plan.prev, all)
	if !ok || id != plan.datasetID {
		return plan.datasetID, plan.versionOrdinal, heads
	}
	base := max(plan.prev.VersionOrdinal, 1)
	heads.versions = datasetVersions(ctx, all, plan.prev, id, base)
	if next <= plan.versionOrdinal {
		return plan.datasetID, plan.versionOrdinal, heads
	}
	if plan.full { // #2141
		_, _ = fmt.Fprintf(warn, "⚠️  --prev-manifest is version %d of dataset %s, whose newest version is %d. This full "+
			"version is version %d\n", base, id, next-1, next)
		return id, next, heads
	}
	_, _ = fmt.Fprintf(warn, "⚠️  --prev-manifest is version %d of dataset %s, whose newest version is %d. This upload is "+
		"version %d, and builds on version %d: it uploads what changed since version %d\n", base, id, next-1, next, base, base)
	return id, next, heads
}

// datasetHeads are what an `upload --incremental` version is held to besides
// --prev-manifest, for its encryption (#1652 review). It is numbered after the
// dataset's newest version, so it follows every version numbered at or after
// --prev-manifest's as the newest, a sibling of --prev-manifest (another
// version at its number, a fork) included. Only the versions numbered as the
// newest, and only when that was above --prev-manifest's, were held to.
type datasetHeads struct {
	// versions are the dataset's versions numbered at or after
	// --prev-manifest's, other than it.
	versions []*manifest.Manifest
	// unread are the manifests under the destination, other than
	// --prev-manifest's, that couldn't be read: any may be one of versions.
	unread []manifest.UnreadableManifest
}

// datasetVersions returns the manifests among all, other than prev, numbered
// from ordinal on in dataset datasetID, prev's, as manifest.NextFullVersion
// counts them.
func datasetVersions(ctx context.Context, all []*manifest.Manifest, prev *manifest.Manifest, datasetID string, ordinal int) []*manifest.Manifest {
	byID := make(map[string]*manifest.Manifest, len(all)+1)
	for _, m := range all {
		byID[m.UploadID] = m
	}
	byID[prev.UploadID] = prev
	fetch := func(_ context.Context, id string) (*manifest.Manifest, error) {
		if m, found := byID[id]; found {
			return m, nil
		}
		return nil, fmt.Errorf("manifest %s is not among those listed", id)
	}
	var out []*manifest.Manifest
	for _, m := range all {
		if m.VersionOrdinal < ordinal || m.UploadID == prev.UploadID {
			continue
		}
		if id, err := manifest.DatasetIDOf(ctx, m, fetch); err == nil && id == datasetID {
			out = append(out, m)
		}
	}
	return out
}

// parentRole is the command an incremental version's parent check speaks for
// (#1625): `upload --incremental` (resumed is ""), or a resume, `cargoship
// resume` or `upload --resume`, finishing the interrupted upload resumed. The
// check is the same; what its refusals and warnings say is the command's.
type parentRole struct {
	resumed string
	// cycle is the command whose cycle the upload resumed is (cycleOf, #1625
	// review): resume.CycleSync, resume.CycleGhostship, cycleUnknown,
	// cycleUnrecorded (#1848), or "" for an upload.
	cycle string
	// again is what to run to resume the upload again, once a check that
	// couldn't run can (#1625 review); a resume's only.
	again string
	// unchanged is set for an upload with no changes, which records no
	// version: its version is checked only for data objects a delete
	// removed (#1818 review round 4).
	unchanged bool
}

// retry is what to do once the check couldn't run: it showed no change, so
// a resume keeps what its upload stored, and its local resume state.
func (r parentRole) retry() string {
	if r.resumed == "" {
		return "Upload again"
	}
	return fmt.Sprintf("Nothing was deleted, and upload %s's local resume state is kept: %s", r.resumed, r.again)
}

// version names the parent, upload id.
func (r parentRole) version(id string) string {
	if r.resumed == "" {
		return fmt.Sprintf("the version this upload builds on (upload %s, --prev-manifest)", id)
	}
	return fmt.Sprintf("the version upload %s builds on (upload %s)", r.resumed, id)
}

// when is when a change the check sees was made.
func (r parentRole) when() string {
	if r.resumed == "" {
		return "while the upload ran"
	}
	return "since upload " + r.resumed + " started"
}

// remedy is what to do once the check refused the version.
func (r parentRole) remedy() string {
	if r.resumed == "" {
		return "Pass the manifest of the dataset's current version as --prev-manifest and upload again"
	}
	// #1625 review: an upload records none of the files a cycle found
	// deleted, so a restore would bring them back. Round 3: a ghostship
	// agent's cycle is redone by the agent.
	const redo = "it builds on the dataset's current version, and records the files the source no longer has, which an " +
		"upload doesn't"
	switch r.cycle {
	case "":
	case cycleUnrecorded: // #1848 item 1
		return "Redo it with the command that started it, as a state saved before v0.52.0 doesn't record which command " +
			"that was: run the same `cargoship sync` again, or let the `cargoship ghostship run` agent run its next cycle, " +
			"either of which builds on the dataset's current version and records the files the source no longer has; or, " +
			"for an upload, upload the source again with `cargoship upload --incremental` and the manifest of the " +
			"dataset's current version as --prev-manifest"
	case resume.CycleSync:
		return "Run the same `cargoship sync` again: " + redo
	case resume.CycleGhostship:
		return "Let the `cargoship ghostship run` agent run its next cycle: " + redo
	default:
		return "Run the same `cargoship sync` again, or, for a `cargoship ghostship run` agent's cycle, let it run its " +
			"next one: " + redo
	}
	return "Upload the source again with `cargoship upload --incremental` and the manifest of the dataset's current " +
		"version as --prev-manifest"
}

// unlisted is the warning that the parent, upload id, can't be listed (err),
// so it isn't checked.
func (r parentRole) unlisted(id string, err error) string {
	if r.unchanged {
		return fmt.Sprintf("⚠️  %s can't be listed (%v), so it isn't checked for data objects a `cargoship delete` "+
			"removed\n", r.version(id), err)
	}
	return fmt.Sprintf("⚠️  %s can't be listed (%v), so it isn't checked before this version is recorded: a delete or "+
		"prune of it %s isn't seen\n", r.version(id), err, r.when())
}

// incrementalParent records the stored state of upload uploadID, the version
// an `upload --incremental` builds on, so it can be checked again just before
// the new version's manifest is written (#1562; syncParent, #1506). A role
// that can't list the destination (write-only) gets a warning and no check.
// #2081: with the size listed of each object, which a resume compares a
// manifest the store's listing gives no ETag of by, where no HEAD gives one,
// and, #2101 review, the time it listed each as last modified. #2111: the
// check at the write warns to warn too (syncParent.tell).
func incrementalParent(ctx context.Context, warn io.Writer, client *s3.Client, bucket, prefix, uploadID string,
	role parentRole) (*syncParent, error) {
	objects, modified, sizes, err := uploadRootListingSized(ctx, client, bucket, prefix, uploadID)
	switch {
	case isAccessDenied(err):
		_, _ = fmt.Fprint(warn, role.unlisted(uploadID, err))
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("record %s: %w", role.version(uploadID), err)
	case !hasFinalManifest(objects):
		return nil, incrementalParentError(role, &parentChangedError{uploadID: uploadID, what: "was deleted"})
	}
	return &syncParent{client: client, bucket: bucket, prefix: prefix, uploadID: uploadID, objects: objects,
		modified: modified, sizes: sizes, warn: warn, version: role.version(uploadID)}, nil
}

// saveSnapshot is resume.SaveParentSnapshot, which a test swaps for one that
// breaks the state directory first, as it breaks once a run holds its
// upload's lock: a run that can't take the lock is refused before it saves
// anything (#3155 review, round 8).
var saveSnapshot = resume.SaveParentSnapshot

// saveParentSnapshot saves p, the version upload uploadID builds on as it is
// stored now, beside the upload's resume state (#1625), so `cargoship
// resume` compares the version with how it was when the upload started. It
// returns the function that removes the snapshot once the run is over,
// unless the run left a state to resume (which removes the snapshot with
// it). A nil p saves nothing. cycle is the command whose cycle the upload
// is, resume.CycleSync or resume.CycleGhostship, or "" for an upload: a
// warning names the version and the resume by it (#1848).
func saveParentSnapshot(warn io.Writer, uploadID string, p *syncParent, cycle string) (drop func()) {
	if p == nil {
		return func() {}
	}
	if err := saveSnapshot(uploadID, p.parentSnapshot()); err != nil {
		version, run := parentRole{}.version(p.uploadID), "this upload"
		switch cycle {
		case resume.CycleSync:
			version, run = fmt.Sprintf("the version this sync builds on (upload %s)", p.uploadID), "this sync"
		case resume.CycleGhostship:
			version = fmt.Sprintf("the version this cycle builds on (upload %s)", p.uploadID)
			run = fmt.Sprintf("this cycle (upload %s)", uploadID)
		}
		// #1906: a resume without it still sees the version deleted, and
		// its data objects gone (#1746); a rewrite before it goes unseen.
		_, _ = fmt.Fprintf(warn, "⚠️  the snapshot of %s couldn't be saved (%v), so a resume of %s doesn't see "+
			"a rewrite of it made before the resume, by `dataset prune` or `balance --execute`\n", version, err, run)
		return func() {}
	}
	return func() {
		// #1965 review N3: only a state a resume takes up keeps it, not one
		// marked completed (#1438), nor one that can't be read.
		if resumableState(uploadID) {
			return
		}
		if err := resume.DeleteParentSnapshot(uploadID); err != nil {
			_, _ = fmt.Fprintf(warn, "⚠️  %v\n", err)
		}
	}
}

// incrementalGuard returns c with p's check run before the write of the new
// version's final manifest (syncParent.guard, #1506), the refusal said for
// role (#1562), and numbered's, a resume's check of its version number
// (#1625 review). With neither it returns c.
func incrementalGuard(p *syncParent, c *s3.Client, role parentRole, numbered *numberCheck) *s3.Client {
	if (p == nil && numbered == nil) || c == nil {
		return c
	}
	check := middleware.InitializeMiddlewareFunc("CargoShipIncrementalParentCheck", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if put, ok := in.Parameters.(*s3.PutObjectInput); ok {
			key := aws.ToString(put.Key)
			if p != nil && p.isNewVersionManifest(key) {
				if err := p.verify(ctx); err != nil {
					var changed *parentChangedError
					if errors.As(err, &changed) {
						err = incrementalParentError(role, changed)
					}
					return middleware.InitializeOutput{}, middleware.Metadata{}, err
				}
			}
			if numbered != nil && numbered.isManifest(key) {
				if err := numbered.check(ctx); err != nil {
					return middleware.InitializeOutput{}, middleware.Metadata{}, err
				}
			}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(check, middleware.After)
		})
	})
}

// numberCheck is a resume's check that no other upload took the version
// number of the upload it resumes, run again just before that upload's final
// manifest is written (#1625 review): it ran only before the resume uploaded
// anything, so a version stored while the resume ran was missed.
type numberCheck struct {
	prefix, uploadID string
	check            func(context.Context) error
}

// isManifest reports whether key is the final manifest of the upload n
// resumes.
func (n *numberCheck) isManifest(key string) bool {
	for _, lp := range manifest.UploadsPrefixes(n.prefix) {
		if id, name, ok := manifest.UploadIDFromKey(lp, key); ok {
			return id == n.uploadID && isFinalManifestName(name)
		}
	}
	return false
}

// refusedRun is the failure of a run whose version a check refused just
// before its manifest was written (incrementalGuard): the version it builds on
// changed (refusedIncremental), or, for a resume of state's upload, another
// upload took its version number, so the upload can't be completed
// (abandonResume), or that couldn't be checked, which keeps its local state
// (#1625 review). It returns nil for any other failure. state is nil for a
// new upload. Every resume shares it (#1740). record records what a
// refused run leaves under its own uploads/<id>/: a resume of a ghostship
// cycle, which deletes nothing, or one whose delete failed (heldRecorder;
// nil when no budget records it).
//
// #2880 review, round 4: hold is the run's budget hold (nil for none). A
// refusal that leaves no resume the way on, as each does but one whose check
// couldn't run, marks it refused (BudgetHold.Refused), so a reservation it
// leaves says to delete what the upload stored and release it, not to resume
// it.
func refusedRun(ctx context.Context, client *s3.Client, bucket, prefix, uploadID string, errs []error,
	role parentRole, state *resume.UploadState, record func([]rootObject) bool, hold *cost.BudgetHold) error {
	if refused := refusedIncremental(ctx, client, bucket, prefix, uploadID, errs, role, record, hold); refused != nil {
		return refused
	}
	if state == nil {
		return nil
	}
	if taken := numberTaken(errs); taken != nil {
		hold.Refused(cost.UploadLocation(bucket, prefix)) // #2880 review, round 4: its state is removed
		return abandonResume(taken, state)
	}
	return numberUnchecked(errs)
}

// refusedIncremental returns the upload's failure when the check of the
// version it builds on refused it (one of errs is a *parentChangedError),
// after deleting what the upload stored under its own uploads/<uploadID>/: no
// manifest names those objects. Its local resume state is removed then too
// (#1625). It returns nil for any other failure.
//
// #1625 review: a check that couldn't run (the version's LIST failed: a 503
// SlowDown, a timeout) shows no change, so a resume deletes nothing and keeps
// its local state, and can run again. It deleted what every run of the upload
// had stored. A new upload's run has no earlier runs, and its failure's
// cleanup has removed what it stored, as for any failed upload.
//
// #2050 review round 1: a resume of a ghostship cycle deletes nothing
// (refusedCycleResume), as the cycle doesn't (refusedCycleVersion), and
// records what it leaves with record. Round 2: so does any other run whose
// delete fails, as under a policy without s3:DeleteObject: what it leaves
// stayed billed and uncounted, though a sync's own refusal counts it
// (refusedVersion, leftCounted).
//
// #2060 review round 1 (Low 2): such a run keeps its local resume state, as
// nothing deleted what it names, so it is marked refused (markRefused), as a
// cycle's is: a later resume of it with no snapshot of the version it builds
// on completed the upload, and the budget counted what this run left twice.
// Only there: a delete that worked removes the state.
//
// #2880 review, round 4: past a check that couldn't run, which leaves the
// upload to a resume, hold is marked refused (BudgetHold.Refused): its state
// is marked refused, or removed, so a reservation it leaves, as when the
// delete fails and what is left can't be listed or recorded, names delete
// and release as the ways on, not the resume that refuses.
//
// #3137, #3155 review: the delete keeps the rule the pipeline's failure
// cleanup keeps (manifest.StoredFinalManifest): nothing is deleted while a
// final manifest of the upload is stored, or whether one is can't be told
// (keptForAnotherRun). A run on another host, or under another home directory, is never under the lock of
// the upload's runs under this state directory: such a run that completed the upload
// stored at this run's keys.
//
// #3155 review, round 2: hold is marked refused only once nothing keeps
// what the upload stored, as the delete is then the way on. Marked before,
// it told a run that kept another run's completed upload to delete what the
// upload's dry run lists; left as it is, it names the resume the refusal
// names (keptForAnotherRun). A delete that fails says the delete's dry run
// the reservation names (refusedDeleteWay).
//
// Round 3: the HEAD and the delete run under the lock of the upload's runs
// under this state directory, which the command holds until it returns
// (Pipeline.Close), and each way on the error gives is the one the
// reservation hold leaves gives (keptForAnotherRun, unansweredLeft).
func refusedIncremental(ctx context.Context, client *s3.Client, bucket, prefix, uploadID string, errs []error,
	role parentRole, record func([]rootObject) bool, hold *cost.BudgetHold) error {
	var changed *parentChangedError
	for _, err := range errs {
		if errors.As(err, &changed) {
			break
		}
	}
	if changed == nil {
		return nil
	}
	refused := incrementalParentError(role, changed)
	if changed.err != nil && role.resumed != "" {
		return refused
	}
	if role.cycle == resume.CycleGhostship {
		hold.Refused(cost.UploadLocation(bucket, prefix))
		return refusedCycleResume(ctx, client, bucket, prefix, uploadID, changed, refused, record)
	}
	if kept := keptForAnotherRun(ctx, client, bucket, prefix, uploadID, changed, refused, record, hold); kept != nil {
		return kept
	}
	hold.Refused(cost.UploadLocation(bucket, prefix))
	if err := deleteUploadRoot(ctx, client, bucket, prefix, uploadID); err != nil {
		said, counted := leftCounted(ctx, client, bucket, prefix, uploadID, record)
		return fmt.Errorf("%w. The objects this upload stored are left under s3://%s/%s%s/%s, and nothing names them: "+
			"%w. With a role that may list and delete them, %s%s", refused, bucket, manifest.UploadsPrefix(prefix),
			uploadID, said, err, refusedDeleteWay(bucket, prefix, uploadID), markRefused(uploadID, changed, counted))
	}
	nothingLeft(record) // #2880 review
	// #1625: nothing is left to resume, so the local resume state goes too. A
	// resumed run keeps it on failure, and it named an upload that was gone.
	if err := resume.DeleteState(uploadID); err != nil {
		return fmt.Errorf("%w. The objects this upload stored were deleted, but not its local resume state: %w", refused, err)
	}
	return fmt.Errorf("%w. The objects this upload stored were deleted%s", refused, unansweredLeft(hold, bucket, prefix,
		uploadID))
}

// keptForAnotherRun returns refused, the refusal of upload uploadID's
// version (changed), with why nothing it stored is deleted (#3137, #3155
// review): a final manifest of the upload is stored, which another run of it
// wrote while this one ran, from this host or another, and which names
// objects at this run's keys (keptOverManifest), or whether one is can't be
// told (keptUntold). It returns nil when S3 answers that no final manifest
// key holds one, and the delete goes ahead.
//
// #3155 review, round 3, item D: hold, the run's budget hold, is marked so
// that the reservation it leaves gives the way on the error gives, and record
// records what a check that can't tell keeps, as a delete that fails records
// what it leaves (leftCounted).
func keptForAnotherRun(ctx context.Context, client *s3.Client, bucket, prefix, uploadID string,
	changed *parentChangedError, refused error, record func([]rootObject) bool, hold *cost.BudgetHold) error {
	key, err := manifest.StoredFinalManifest(ctx, client, bucket, prefix, uploadID)
	switch {
	case key == "":
		return nil
	case err == nil:
		return keptOverManifest(bucket, prefix, uploadID, key, refused, hold)
	}
	location := cost.UploadLocation(bucket, prefix)
	if resume.StateExists(uploadID) {
		hold.Refused(location) // item D1: its state is marked refused, or its failure to be is said
	} else {
		hold.ResumeStateRemoved(location) // item D2: no resume is a way on
	}
	said, counted := leftCounted(ctx, client, bucket, prefix, uploadID, record) // item D3
	return keptUntold(bucket, prefix, uploadID, key, err, changed, refused, said, counted)
}

// keptOverManifest is keptForAnotherRun's refusal when a final manifest of
// the upload is stored, at key. #3155 review, round 2: it names the resume,
// which finds the upload completed, only when the upload's local resume
// state is there; otherwise, the delete's dry run, which reads the manifest
// and so says to delete nothing. What is left isn't recorded in the budget:
// another run's upload is that run's to record.
//
// Round 3, item D2: hold, the run's budget hold, is left as it is when the
// resume is the way on, as the reservation it leaves names the resume too;
// otherwise it is marked as one whose resume state is gone
// (BudgetHold.ResumeStateRemoved), so the reservation names the delete's
// dry run, as the error does.
func keptOverManifest(bucket, prefix, uploadID, key string, refused error, hold *cost.BudgetHold) error {
	found := fmt.Sprintf("Nothing was deleted: a final manifest of upload %s is stored, s3://%s/%s, which another run "+
		"of the upload wrote while this one ran, and it names objects at this run's keys (#3137)", uploadID, bucket, key)
	if resume.StateExists(uploadID) {
		return fmt.Errorf("%w. %s. Its local resume state is kept: `cargoship resume %s` finds the upload completed, "+
			"and `cargoship resume clean --completed` then removes the state", refused, found, shellArg(uploadID))
	}
	hold.ResumeStateRemoved(cost.UploadLocation(bucket, prefix))
	return fmt.Errorf("%w. %s. It has no local resume state on this machine, so nothing is left to resume: %s", refused,
		found, refusedDeleteWay(bucket, prefix, uploadID))
}

// keptUntold is keptForAnotherRun's refusal when whether a final manifest of
// the upload is stored can't be told: the HEAD of key failed with err. said
// is what leftCounted says of what the upload stored, which is left, and
// counted whether the budget counts it. The local resume state, when there is
// one, is kept and marked refused (markRefused).
//
// #3155 review, round 3, item D1: the way on is the delete's dry run, which
// reads the same keys once S3 answers it (manifest.HeadUntoldRemedy), with or
// without the state, as the reservation the run's budget hold leaves, which
// is marked refused, or as one whose resume state is gone, names it. A
// resume of a state marked refused is refused before it writes anything.
func keptUntold(bucket, prefix, uploadID, key string, err error, changed *parentChangedError, refused error,
	said string, counted bool) error {
	untold := fmt.Sprintf("Nothing was deleted: whether a final manifest of upload %s is stored can't be told (HEAD "+
		"s3://%s/%s: %v), and one another run of the upload wrote would name objects at this run's keys (#3137)",
		uploadID, bucket, key, err)
	state := "with no local resume state on this machine for a resume to take up"
	mark := markRefused(uploadID, changed, counted)
	switch {
	case !resume.StateExists(uploadID):
	case mark == "":
		state = fmt.Sprintf("and its local resume state is kept, marked refused, so a resume refuses it before it "+
			"writes anything; once you are done with what is left, `cargoship resume clean %s` removes the state",
			shellArg(uploadID))
	default:
		state = "and its local resume state is kept"
	}
	return fmt.Errorf("%w. %s. What this upload stored is left under s3://%s/%s%s, %s. The delete's dry run reads the "+
		"same keys: %s; then %s%s", refused, untold, bucket, manifest.UploadKey(prefix, uploadID, ""), said, state,
		manifest.HeadUntoldRemedy(bucket, err), refusedDeleteWay(bucket, prefix, uploadID), mark)
}

// refusedDeleteWay is the way on of a refused run whose upload's objects are
// left with no resume to take them up (#3155 review, round 2): the dry run
// of the upload's delete, and the delete, as the reservation its budget hold
// leaves names them (cost.CheckUploadCommand, cost.DeleteUploadCommand).
func refusedDeleteWay(bucket, prefix, uploadID string) string {
	location := cost.UploadLocation(bucket, prefix)
	return pipeline.DeleteDryRunWay(cost.CheckUploadCommand(location, uploadID),
		cost.DeleteUploadCommand(location, uploadID), uploadID)
}

// uploadProgressLine is the progress callback of an upload on a terminal:
// it writes the run's progress on one line of out, the writer as it is when
// the run starts (#1279: stderr under --json), so a tick that lands after the
// run can't write into the JSON.
func uploadProgressLine(out io.Writer) func(pipeline.Progress) {
	return func(p pipeline.Progress) {
		// Clear the line and move the cursor to its start. #2815: the CLI's
		// own control sequence, written as it is.
		_, _ = fmt.Fprint(termsafe.Raw(out), "\r\033[K")
		mbps := float64(p.BytesPerSecond) / (1024 * 1024)
		_, _ = fmt.Fprintf(out, "🚢 Uploading: %d files | %.2f GB | %d chunks | %.1f MB/s | %s", p.FilesProcessed,
			float64(p.BytesProcessed)/(1024*1024*1024), p.ChunksCompleted, mbps, p.ElapsedTime.Round(time.Second))
	}
}

// incrementalParentError is changed, the parent check sync shares (#1506),
// said for role.
func incrementalParentError(role parentRole, changed *parentChangedError) error {
	return &incrementalParentChangedError{role: role, changed: changed}
}

// incrementalParentChangedError is an incremental upload refusing to record
// its version because the version it builds on changed (#1562), as role says
// it: `upload --incremental`, while it ran, or `cargoship resume`, since the
// upload it finishes started (#1625). It unwraps to the *parentChangedError.
type incrementalParentChangedError struct {
	role    parentRole
	changed *parentChangedError
	// at is when a check that couldn't run ran (#2121 review L1): "" just
	// before the version's manifest is written, or checkedAtResumeStart.
	at string
}

// checkedAtResumeStart is when a resume's check of the version its upload
// builds on, against the snapshot the upload took (resumedParent), runs.
const checkedAtResumeStart = "when this resume started, before it stored anything"

// Error says what changed, for the command that refused.
func (e *incrementalParentChangedError) Error() string {
	if e.changed.err != nil {
		// #1625 review: the check couldn't run, which shows no change.
		// #2026 review nit: a HEAD at the write that couldn't show the
		// manifest unchanged, where the listing showed it there.
		shown := "it can't be shown to be there"
		var unshown *unshownUnchangedError
		if errors.As(e.changed.err, &unshown) {
			shown = "it can't be shown unchanged"
		}
		// #2121 review L1: a resume's check when it starts said it ran just
		// before the manifest was written.
		at := e.at
		if at == "" {
			at = "just before this version's manifest was written"
		}
		return fmt.Sprintf("%s %s %s: %v; %s, so the version was not recorded. %s", e.role.version(e.changed.uploadID),
			e.changed.what, at, e.changed.err, shown, e.role.retry())
	}
	return fmt.Sprintf("%s %s %s; the new version would chain to it and might not restore, so it was not recorded. %s",
		e.role.version(e.changed.uploadID), e.changed.what, e.role.when(), e.role.remedy())
}

// Unwrap returns the shared check's *parentChangedError.
func (e *incrementalParentChangedError) Unwrap() error { return e.changed }

// storedVersion returns the read of upload id's final manifest in store's
// destination, as a restore reads it (readVersion), the encrypted form first
// when encrypted. #1796: the source names the ETag of the object read.
func storedVersion(store syncManifestStore, id string,
	encrypted bool) func(context.Context) (*manifest.Manifest, manifest.ManifestSource, error) {
	return func(ctx context.Context) (*manifest.Manifest, manifest.ManifestSource, error) {
		return store.readVersionWith(ctx, id, encrypted, manifest.DownloadOptions{ETag: true})
	}
}

// checkIncrementalParentData returns an *incrementalParentDataError when the
// version an incremental upload builds on, p's, is missing data objects of
// its own: ones its manifest names under its own uploads/<id>/ that aren't
// stored (#1746; syncParent.checkData, #1638). The new version would record
// the files it doesn't change as stored, at objects that are gone. role says
// whose upload it is: an `upload --incremental`'s, or a resume's.
//
// #1761 review round 2: the manifest judged is the one the destination holds,
// which stored reads, not local, the --prev-manifest file. `cargoship balance
// --execute` moves an upload's chunks and rewrites its manifest, so a copy
// saved before it names chunks that are gone, and the refusal said to finish
// the delete of a healthy version. The version is listed again before it is
// refused, since p was listed before the manifest was read. A manifest S3 or
// KMS refuses to read (a write-only role) is judged by local instead, and a
// refusal then says it can't tell a rebalance from a delete; with no local
// (`cargoship resume`, which takes no --prev-manifest), it gets a warning and
// no check. A nil p (a role that can't list the destination) has nothing to
// check against.
//
// #1761 review round 3: a listing that accepts the version is p's snapshot
// from then on. It was only judged, and p kept the first, so the check just
// before the new manifest is written saw the chunk a rebalance vacated as
// lost, refused the version, and deleted everything the upload stored (for
// a resume, every run's). The second listing was taken after m was read, so
// it holds every object m names, and a change after it is still seen then.
//
// #1796: but not a rewrite of m itself between the read and that listing,
// which holds the rewritten manifest. So the snapshot holds the ETag of the
// manifest object read, as stored reports it, and the check at the write
// sees such a rewrite as one after the judgment (#1562). #1796 review: a
// read that reports no ETag, as from a proxy or an S3-compatible store, is
// refused. It left the listing's, so the rewrite was adopted.
//
// #2111: a manifest no read was let read, on a store whose listing gave no
// ETag of it, is held for the check at the write by a HEAD's ETag, or by its
// size and time listed (holdUnreadManifest). Nothing of it was.
func checkIncrementalParentData(ctx context.Context, warn io.Writer, p *syncParent, role parentRole,
	local *manifest.Manifest, stored func(context.Context) (*manifest.Manifest, manifest.ManifestSource, error)) error {
	if p == nil {
		return nil
	}
	m, src, err := stored(ctx)
	var unread error
	switch {
	case isAccessDenied(err) && local == nil:
		_, _ = fmt.Fprintf(warn, "⚠️  the manifest of %s can't be read (%v), so it isn't checked for data objects a "+
			"`cargoship delete` removed\n", role.version(p.uploadID), err)
		return holdUnreadManifest(ctx, p, role)
	case isAccessDenied(err):
		m, unread = local, err
	case err != nil:
		return fmt.Errorf("read the manifest of %s, to check that its data objects are stored: %w",
			role.version(p.uploadID), err)
	}
	var lost *parentDataLostError
	if err := p.checkData(m); !errors.As(err, &lost) {
		if err == nil && unread != nil {
			_, _ = fmt.Fprintf(warn, "⚠️  the manifest of %s can't be read (%v), so its data objects were checked against "+
				"the --prev-manifest file, which names them as they were when it was saved\n", role.version(p.uploadID), unread)
			return holdUnreadManifest(ctx, p, role)
		}
		if err == nil && unread == nil {
			if err := holdIncrementalRead(ctx, p, role, src); err != nil {
				return err
			}
		}
		return err
	}
	if unread == nil {
		// p was listed before m was read, so a rebalance between the two
		// may have left m naming chunks written after the listing. Each
		// object m names was written before m was read, so a listing after
		// that holds them all unless some were deleted.
		now, modified, sizes, err := uploadRootListingSized(ctx, p.client, p.bucket, p.prefix, p.uploadID)
		if err != nil {
			return fmt.Errorf("list %s again, to check that its data objects are stored: %w", role.version(p.uploadID), err)
		}
		again := &syncParent{bucket: p.bucket, prefix: p.prefix, uploadID: p.uploadID, objects: now}
		if err := again.checkData(m); !errors.As(err, &lost) {
			if err == nil {
				if !manifest.ETagGiven(src.ETag) {
					return fmt.Errorf("no ETag was reported for s3://%s/%s, the manifest of %s, when it was read to "+
						"check that its data objects are stored, so a rewrite of it after the read can't be told (#1796). "+
						"Its data objects changed between a listing of them and the read, as a `cargoship balance "+
						"--execute` moves them; run the command again", src.Bucket, src.Key, role.version(p.uploadID))
				}
				first := p.objects
				// #2081, #2101 review: the sizes and times this listing gave.
				p.objects, p.modified, p.sizes = now, modified, sizes
				if listed, ok := now[src.Key]; ok && listed == "" {
					// #2026: a listing that gives no ETag, as an
					// S3-compatible store's may, is read again by a HEAD,
					// as a sync's is (holdUnlisted).
					if err := p.holdUnlisted(ctx, src, role.version(p.uploadID)); err != nil {
						return err
					}
				} else {
					now[src.Key] = readETag(listed, src.ETag)
				}
				dropStoredSinceTheRead(now, first, manifest.ManifestReadOrder(p.prefix, p.uploadID), src.Key)
			}
			return err
		}
	}
	return &incrementalParentDataError{role: role, lost: lost, unread: unread}
}

// holdIncrementalRead holds src, the manifest object of p's version that
// checkIncrementalParentData read and judged against p's first listing,
// when that listing gave no ETag for its key, as an S3-compatible store's
// may (#2026 review M). The listing came before the read, so it can't show a
// rewrite after it, and neither can the one at the write. A HEAD after the
// read reads the key instead (holdUnlisted): one request, on such a store
// only. The same ETag as the read's is kept, so the check at the write HEADs
// the key again (headUnlisted). Another is a rewrite since the read, which
// that check refuses. A read that reported no ETag either leaves nothing to
// compare a HEAD with, and a HEAD that gives none is a store that reports
// none: either is refused here, before anything is stored, not after the
// upload, at the write, on every run (#2026 review L1). A listing that gave
// the key's ETag holds it as listed, as before.
func holdIncrementalRead(ctx context.Context, p *syncParent, role parentRole, src manifest.ManifestSource) error {
	if listed, ok := p.objects[src.Key]; !ok || listed != "" {
		return nil
	}
	if !manifest.ETagGiven(src.ETag) {
		return fmt.Errorf("no ETag was reported for s3://%s/%s, the manifest of %s, when it was read to check "+
			"that its data objects are stored, and the listing of its objects gave none either, so a rewrite of it "+
			"after the read can't be told (#2026), and this run stored nothing. S3 reports one for every read; an "+
			"endpoint in front of it that drops the ETag header, as a proxy or an S3-compatible store may, has to "+
			"pass it on", src.Bucket, src.Key, role.version(p.uploadID))
	}
	return p.holdUnlisted(ctx, src, role.version(p.uploadID))
}

// holdUnreadManifest holds each final manifest of p's version that p's
// listing gave no ETag for, as a store's listing may that isn't S3's, when
// role may not read it, so checkIncrementalParentData read none (#2111): a
// HEAD reads its ETag, which the check at the write HEADs it again against
// (headUnlisted), or, where S3 denies the HEAD too, says why there is none
// (headless), and the check at the write compares its size and the time it
// is listed as last modified (sizeHeadless, modifiedHeadless). Nothing of it
// was held, so a manifest written over it while the upload ran was listed
// with "" again, and the new version was recorded on it. It makes no request
// on a store whose listings give ETags. A HEAD that shows it rewritten since
// the listing (rewrittenSinceListing) is refused now, before anything is
// stored: the data objects were checked against the --prev-manifest file, or
// not at all, and the HEAD's ETag would be held as the listing's.
func holdUnreadManifest(ctx context.Context, p *syncParent, role parentRole) error {
	err := p.headManifests(ctx)
	var changed *parentChangedError
	switch {
	case errors.As(err, &changed):
		// The HEAD came after the upload started, so the rewrite was made
		// while it ran: no listing failed, and it is a change, not a check
		// that couldn't run.
		return incrementalParentError(role, &parentChangedError{uploadID: changed.uploadID,
			what: fmt.Sprintf("%s (%v)", changed.what, changed.err)})
	case err != nil:
		return fmt.Errorf("check %s: %w", role.version(p.uploadID), err)
	}
	return nil
}

// dropStoredSinceTheRead leaves out of now, a listing taken after the read
// of the manifest at key read, each final manifest at a key a read tries
// before it (order, manifest.ManifestReadOrder) that first, the listing
// taken before the read, didn't hold as it is now (#1971 review). One stored
// between the read and the listing, as a balance or a prune of a
// legacy-root version that writes the current key and stops before
// RemoveLegacyManifests stores one, is what a reader resolves the version by
// now. In the snapshot, the check at the write took it for the manifest
// judged and refused nothing; out of it, that check sees it (compare). One
// the first listing held, as an encrypted manifest beside the plaintext one
// a plaintext-first read judged, stays. One first didn't hold was stored
// since, though a listing that gives no ETags lists it with the "" a
// missing key reads as (#2014 review L1); a nil first held none.
func dropStoredSinceTheRead(now, first map[string]string, order []string, read string) {
	if !slices.Contains(order, read) {
		return
	}
	for _, k := range order {
		if k == read {
			return
		}
		etag, ok := now[k]
		if was, held := first[k]; ok && (!held || was != etag) {
			delete(now, k)
		}
	}
}

// readETag is the ETag the snapshot holds for the manifest object a read
// parsed (#1796): read, as the read reported it, or listed, as a listing
// after it reported it, when the two are one ETag but for the quotes around
// it, which a proxy or an S3-compatible store may drop from one and not the
// other (manifest.ObjectStamp.SameObject). The check at the write compares
// listings, so a rewrite between the read and the listing is seen there.
func readETag(listed, read string) string {
	if manifest.SameETag(listed, read) {
		return listed
	}
	return read
}

// incrementalParentDataError is an incremental upload refusing to build on a
// version missing data objects of its own (#1746), as sync refuses one
// (#1638), said for role. unread is why the version's stored manifest
// couldn't be read, when the --prev-manifest file was judged instead (#1761
// review round 2). notRegular are the paths, now not regular files, whose
// copy the version records is one of those objects (lostNotRegular, #1818
// review round 4). It unwraps to the *parentDataLostError.
type incrementalParentDataError struct {
	role       parentRole
	lost       *parentDataLostError
	unread     error
	notRegular []string
}

// lostNotRegular is err, from checkIncrementalParentData of the version plan
// builds on, with the paths plan kept out for not being regular files whose
// copy that version records is among the data objects it found missing
// (#1818 review round 4). Such a path can't be uploaded again, so no stored
// copy of it remains, and the refusal names it. checkData records a missing
// object by the key a read finds it at, having found it at none of that key's
// alternates, so the copy's key is looked up alone (#1889). Any other err is
// returned as it is.
func lostNotRegular(err error, plan *incrementalPlan, prefix string) error {
	var de *incrementalParentDataError
	if !errors.As(err, &de) {
		return err
	}
	lost := make(map[string]bool, len(de.lost.lost))
	for _, k := range de.lost.lost {
		lost[k] = true
	}
	at := manifest.NewObjectKeys(plan.prev, prefix)
	for _, e := range plan.notRegular {
		if e.Tracked && e.Previous.S3Key != "" && lost[at.Key(e.Previous.S3Key)] {
			de.notRegular = append(de.notRegular, e.Path)
		}
	}
	return err
}

// namedLostPaths quotes the first maxNamedLostPaths of paths, and counts the
// rest (#1818 review round 3).
func namedLostPaths(paths []string) string {
	quoted := make([]string, 0, min(len(paths), maxNamedLostPaths))
	for _, p := range paths[:min(len(paths), maxNamedLostPaths)] {
		quoted = append(quoted, strconv.Quote(p))
	}
	named := strings.Join(quoted, ", ")
	if n := len(paths) - maxNamedLostPaths; n > 0 {
		named += fmt.Sprintf(", and %d more", n)
	}
	return named
}

// #1761 review round 3: a delete of the version is said only as what to run
// if one was interrupted, since data objects that aren't stored don't show
// one was. A resume's refusal names the delete of what the resumed upload
// stored first (resumeParentRefusal, then): its partial manifest names the
// version as the one it builds on, so `cargoship delete` refuses the
// version's delete while it is there. #1818 review round 4: then it names
// the paths, now not regular files, of which no stored copy remains.
func (e *incrementalParentDataError) Error() string {
	msg := e.refusal()
	if n := len(e.notRegular); n > 0 {
		msg += fmt.Sprintf(". %d path(s) are no longer regular files and can't be uploaded again; the copy upload %s "+
			"recorded for each isn't stored, so no stored copy of them remains: %s", n, e.lost.uploadID,
			namedLostPaths(e.notRegular))
	}
	return msg
}

// refusal is Error without the paths no stored copy of remains.
func (e *incrementalParentDataError) refusal() string {
	l := e.lost
	switch {
	case e.unread != nil:
		// #1761 review round 2: the file may predate a rebalance, so this
		// can't say the version was deleted. #1802: it names a delete of the
		// version only to finish one the user ran, and says not to run it
		// otherwise (ranDelete), and the causes follow a sentence about the
		// copy, so they name the version.
		why := fmt.Sprintf("doesn't hold %d of the %d data objects the --prev-manifest file names under its own "+
			"uploads/%s/ (%s among them), and its manifest in the destination can't be read (%v) to tell why: "+
			"`cargoship balance --execute` moves an upload's chunks and rewrites its manifest, so a copy saved "+
			"before it names chunks that are gone. A `cargoship delete` interrupted before it removed the manifest "+
			"leaves the version itself without them, as does removing its objects outside CargoShip. A version "+
			"built on it might record files as stored that wouldn't restore", len(l.lost), l.named, l.uploadID,
			l.lost[0], e.unread)
		if e.role.resumed != "" {
			// Round 3: `upload --resume` judges the file too, when the
			// stored manifest can't be read. Which it is isn't known, so
			// nothing is deleted. #1802: then the way on, as the other
			// form says it.
			return fmt.Sprintf("upload %s, the version upload %s builds on, %s, so the resume uploaded nothing. "+
				"Nothing was deleted, and upload %s's local resume state is kept. If the version was rebalanced, "+
				"download its manifest again with a role that can read it, and run the same command with --resume "+
				"and that file as --prev-manifest. Otherwise delete what upload %s stored with `cargoship delete "+
				"%s`. Then, %s: while upload %s's partial manifest names it as the version it builds on, that "+
				"delete is refused. %s. %s", l.uploadID, e.role.resumed, why, e.role.resumed, e.role.resumed,
				shellArg(e.resumedURL()), ranDelete(l), e.role.resumed, ranDeleteOnly, e.role.remedy())
		}
		return fmt.Sprintf("upload %s, the version this upload builds on (--prev-manifest), %s, so nothing was "+
			"uploaded. If it was rebalanced, download its manifest again with a role that can read it and pass "+
			"that as --prev-manifest; otherwise upload without --incremental to store every file. %s. %s",
			l.uploadID, why, sentence(ranDelete(l)), ranDeleteOnly)
	case e.role.resumed != "":
		return fmt.Sprintf("upload %s, the version upload %s builds on, %s. %s A version built on it would record "+
			"its files as stored, and they wouldn't restore, so the resume uploaded nothing", l.uploadID,
			e.role.resumed, l.what(), lostDataCauses)
	}
	return fmt.Sprintf("upload %s, the version this upload builds on (--prev-manifest), %s. %s A version built on "+
		"it would record its files as stored, and they wouldn't restore, so nothing was uploaded. %s. Then upload "+
		"again with --prev-manifest naming another version of the dataset, or upload without --incremental to "+
		"store every file", l.uploadID, l.what(), lostDataCauses, sentence(l.ifInterrupted()))
}

// then is what a resume's refusal says to run once what the resumed upload
// stored is deleted (abandonResumeThen, #1761 review round 3): the delete of
// the version, if one was interrupted, which is refused until then, and the
// way on.
func (e *incrementalParentDataError) then() string {
	l := e.lost
	return fmt.Sprintf("Then, %s: while upload %s's partial manifest names it as the version it builds on, that "+
		"delete is refused. %s", l.ifInterrupted(), e.role.resumed, e.role.remedy())
}

// ranDelete is the delete of the version a refusal judged by the
// --prev-manifest file names (#1802): only to finish a delete the user ran,
// since the file may predate a rebalance of a healthy version, and always
// followed by ranDeleteOnly. A delete still refuses a version others build on.
// It is a clause; sentence starts a sentence with it.
func ranDelete(l *parentDataLostError) string {
	return fmt.Sprintf("if you ran `cargoship delete` of upload %s and it was interrupted, finish it with "+
		"`cargoship delete %s`", l.uploadID, shellArg(l.url()))
}

// ranDeleteOnly follows ranDelete.
const ranDeleteOnly = "Don't run it otherwise: the version may be healthy, and only rebalanced since this file " +
	"was saved"

// resumedURL is the S3 URL of the resumed upload, as `cargoship delete`
// takes it.
func (e *incrementalParentDataError) resumedURL() string {
	return "s3://" + e.lost.bucket + "/" + manifest.UploadsPrefix(e.lost.prefix) + e.role.resumed
}

func (e *incrementalParentDataError) Unwrap() error { return e.lost }

// prevManifestLocated returns the check that --prev-manifest's upload is in the
// destination (#1087). The new version chains to it, and restore fetches the
// chain from the destination, so a parent from another bucket or prefix is one
// restore can't find. The check looks for the upload's manifest in the
// destination rather than comparing the bucket and prefix the manifest records,
// so an archive that was copied or moved there (#1023) still chains.
//
// When the destination can't be checked (a write-only role has no
// s3:GetObject, so HEAD is denied), the recorded location decides: the
// destination's own manifest continues, with a warning, and any other is
// refused.
func prevManifestLocated(s3Client *s3.Client, bucket, prefix string) func(context.Context, *manifest.Manifest) error {
	return func(ctx context.Context, prev *manifest.Manifest) error {
		found, err := uploadManifestExists(ctx, s3Client, bucket, prefix, prev.UploadID)
		if found {
			return nil
		}
		written := fmt.Sprintf("s3://%s/%s", prev.Bucket, manifest.NormalizePrefix(prev.Prefix))
		if err != nil {
			if prev.Bucket == bucket && manifest.NormalizePrefix(prev.Prefix) == prefix {
				_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  could not check that the --prev-manifest upload %s is in s3://%s/%s (%v); "+
					"its manifest was written there, so continuing\n", prev.UploadID, bucket, prefix, err)
				return nil
			}
			return fmt.Errorf("%w: --prev-manifest is upload %s, written to %s, not this upload's destination s3://%s/%s, "+
				"and the destination could not be checked for it (%w). The new version would chain to a parent restore may not "+
				"fetch from the destination; pass the manifest of an upload in the destination", ErrUsage,
				prev.UploadID, written, bucket, prefix, err)
		}
		return fmt.Errorf("%w: --prev-manifest is upload %s (written to %s), and s3://%s/%s holds no manifest for it. "+
			"The new version would chain to a parent restore can't fetch from the destination; "+
			"pass the manifest of an upload in the destination", ErrUsage,
			prev.UploadID, written, bucket, prefix)
	}
}

// nameSkipCap sets the opt-in of each pipeline.SkipCapError in errs that names
// none to `upload --incremental`'s --max-delete-percent, which sets the cap
// (#2483 review round 2, nit 1). The pipeline names a sync's and a watch
// path's, and none for an upload, which has no flag for it without
// --incremental.
func nameSkipCap(errs []error) {
	for _, err := range errs {
		var capped *pipeline.SkipCapError
		if errors.As(err, &capped) && capped.OptIn == "" {
			capped.OptIn = "--max-delete-percent"
		}
	}
}

// refuseIncrementalDowngrade fails an `upload --incremental` that would write
// the next version of an encrypted dataset with weaker encryption than prev's,
// its --prev-manifest (#1652; sync's rule, #990): under the bucket's default
// encryption, or with a plaintext manifest listing the changed files. A
// different key is allowed (rotation). A full upload, without --incremental,
// is how to drop encryption deliberately; way says how past a refusal. It
// runs before the guard judges prev's chain, so nothing shows prev's data
// stored under the key its manifest records, and it names none (#2844).
func refuseIncrementalDowngrade(prev *manifest.Manifest, kmsKeyID string, encryptManifest bool, way incrementalWay) error {
	if prev == nil {
		return nil
	}
	return refuseWeakerEncryption(prev, "the version this upload builds on (upload "+prev.UploadID+way.prevFlag()+")",
		way.encryption, kmsKeyID, encryptManifest, nil)
}

// refuseHeadDowngrade fails an `upload --incremental` whose new version, the
// dataset's HEAD once written (versionFromHead, #1562), would have weaker
// encryption than heads, the versions it follows as HEAD (#1652 review;
// datasetHeads.versions). Its encryption was held only to --prev-manifest's,
// so a plaintext version written on an older plaintext one became HEAD above
// an encrypted one. way says how past a refusal. No guard judges heads, so
// it names no key their manifests record (#2844).
func refuseHeadDowngrade(heads []*manifest.Manifest, prevUploadID, kmsKeyID string, encryptManifest bool, way incrementalWay) error {
	for _, h := range heads {
		if h.UploadID == prevUploadID {
			continue
		}
		version := fmt.Sprintf("version %d of this dataset (upload %s), numbered at or after %s, which this "+
			"upload follows as the newest version,", h.VersionOrdinal, h.UploadID, way.prevName())
		if err := refuseWeakerEncryption(h, version, way.encryption, kmsKeyID, encryptManifest, nil); err != nil {
			return err
		}
	}
	return nil
}

// refuseFloorUnread is `upload --incremental`'s refusal of the manifests
// under the destination, unread, that the format floor refuses (#3166
// review round 10): any may be a version of this dataset that the upload
// would follow as its newest, and sync is refused on them
// (unreadableManifestsWay). versionFromHead warned of them, and the upload
// went on, or refuseUnreadHeadDowngrade refused it as a usage error, exit 2,
// saying to make the manifest readable. Each refusal gives its way on, once
// (floor.Join); this adds the step before the next run (way.next), as
// sync's does. Round 11: every resume of an interrupted incremental upload
// refuses them too (judgeResumedVersion), where `upload --resume` alone did.
func refuseFloorUnread(unread []manifest.UnreadableManifest, way incrementalWay) error {
	return floorUnreadRefusal(func(n int) string {
		return fmt.Sprintf("upload refused: %d manifest(s) under the destination can't be read, and any of them may "+
			"be a version of this dataset that this upload would follow as its newest", n)
	}, unread, way.next())
}

// floorUnreadRefusal is the refusal, headed by head of their count, of the
// manifests of unread the format floor refuses, or nil when
// it refuses none: each with its refusal, each way on once (floor.Join),
// and, for those a release before v0.58.0 wrote, the step before next, the
// run that follows: to remove each such upload with that release's
// `cargoship delete`. The others are left to the caller's checks.
func floorUnreadRefusal(head func(n int) string, unread []manifest.UnreadableManifest, next string) error {
	var refused []error
	var below []string
	for _, u := range unread {
		if !floor.Refused(u.Err) {
			continue
		}
		refused = append(refused, fmt.Errorf("upload %s: %w", u.UploadID, u.Err))
		if errors.Is(u.Err, floor.ErrBelow) {
			below = append(below, u.UploadID)
		}
	}
	if len(refused) == 0 {
		return nil
	}
	step := ""
	if len(below) > 0 {
		what := "the upload"
		if len(below) > 1 {
			what = "each such upload"
		}
		step = fmt.Sprintf("\nA release before %s wrote the manifest of %s: before %s, also remove %s with that "+
			"release's `cargoship delete`", floor.Release, uploadsNamed(below), next, what)
	}
	return fmt.Errorf("%s:\n%w%s", head(len(refused)), floor.Join(refused...), step)
}

// refuseUnreadHeadDowngrade is refuseHeadDowngrade for the manifests under
// the destination that couldn't be read (datasetHeads.unread, #1652 review):
// any may be a version the new one follows as HEAD, an encrypted manifest
// this role can't decrypt most of all, so the new version is held to the
// encryption each is stored with, as HEAD requests show it (unreadEncryption).
// They were left out, so a plaintext version was written above an encrypted
// one that couldn't be read. way says how past a refusal.
func refuseUnreadHeadDowngrade(ctx context.Context, c manifest.S3ObjectReader, bucket, prefix string,
	unread []manifest.UnreadableManifest, kmsKeyID string, encryptManifest bool, way incrementalWay) error {
	if encryptManifest {
		return nil // as strong as any: --encrypt-manifest needs --kms-key-id
	}
	for _, u := range unread {
		kms, encrypted, what := unreadEncryption(ctx, c, bucket, prefix, u.UploadID)
		var pass string
		switch {
		case encrypted:
			pass = "--kms-key-id and --encrypt-manifest"
		case kms && kmsKeyID == "":
			pass = "--kms-key-id"
		default:
			continue
		}
		return fmt.Errorf("%w: upload %s, a manifest under the destination that can't be read (%v), %s, and may be a "+
			"version of this dataset that this upload would follow as its newest; %s",
			ErrUsage, u.UploadID, u.Err, what, way.unread(pass))
	}
	return nil
}

// unreadEncryption says how upload id's final manifest, one that couldn't be
// read, is stored, from HEAD requests: as an encrypted manifest (kms and
// encrypted both, as --encrypt-manifest needs a key), as a plaintext one
// under a KMS key (kms), or under neither, when what is "". What the HEADs
// can't show counts as the strongest it could be. what says which, for a
// refusal.
func unreadEncryption(ctx context.Context, c manifest.S3ObjectReader, bucket, prefix, id string) (kms, encrypted bool, what string) {
	src, err := manifest.LocateManifest(ctx, c, bucket, prefix, id, true)
	switch {
	case err == nil:
		return true, true, fmt.Sprintf("has an encrypted manifest, s3://%s/%s", src.Bucket, src.Key)
	case !noManifestThere(err):
		return true, true, fmt.Sprintf("can't be shown not to have an encrypted manifest (%v)", err)
	}
	if src, err = manifest.LocateManifest(ctx, c, bucket, prefix, id, false); err != nil {
		if noManifestThere(err) {
			return false, false, "" // deleted since it was listed
		}
		return true, true, fmt.Sprintf("can't be shown not to be encrypted (%v)", err)
	}
	out, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(src.Key)})
	switch {
	case err != nil:
		return true, false, fmt.Sprintf("has a plaintext manifest whose encryption can't be read (%v)", err)
	case out.ServerSideEncryption == types.ServerSideEncryptionAwsKms, out.ServerSideEncryption == types.ServerSideEncryptionAwsKmsDsse:
		return true, false, fmt.Sprintf("has a plaintext manifest stored under KMS key %s", aws.ToString(out.SSEKMSKeyId))
	}
	return false, false, ""
}

// incrementalRole is the role of the version an `upload --incremental`
// builds on, its --prev-manifest's, for guardedChain (#1652): a role that
// can't read the chain (a write-only one) gets a warning and no check, as
// the other --prev-manifest checks do.
var incrementalRole = chainRole{name: "the version this upload builds on (--prev-manifest)", skipUnread: true}

// incrementalWay says how past an `upload --incremental` refusal to build on
// a version (#1652): pass the flags that keep its encryption, or upload
// without --incremental to store a full version that doesn't build on it.
// #1652 review round 3: a resumed upload can do neither, since a resume keeps
// the --incremental and the encryption the upload started with
// (resumeIncremental, resumeEncryption), so it is told to start over with
// --force-restart. resumed is the ID of the upload a resume continues, ""
// for a new upload.
//
// #1740: by is the command that resumes it when that takes no --prev-manifest
// and none of upload's flags, `cargoship resume` (resumeByCommand) or `create
// upload --resume` (resumeByCreate), so its refusals name that command's way
// past; "" for upload.
//
// #2620 review: flags are the trust flags a `cargoship resume` was given
// (resumeTrustFlags), which each `cargoship resume` command its refusals name
// repeats: without them, that command refuses the version the flags trusted.
type incrementalWay struct{ resumed, by, flags string }

// The resumes that take no --prev-manifest, as incrementalWay.by (#1740).
const (
	resumeByCommand = "cargoship resume"
	resumeByCreate  = "create upload --resume"
)

// chain is the role of the version the upload builds on in what the chain
// judgment says: upload's --prev-manifest, or the version the resumed upload
// builds on for a resume that takes none (#1740).
func (w incrementalWay) chain() chainRole {
	if w.by == "" {
		return incrementalRole
	}
	return chainRole{name: "the version upload " + w.resumed + " builds on", skipUnread: true}
}

// trust is the way past the chain judgment's refusal of a plaintext manifest
// it can't authenticate, when the manifest is known to be genuine:
// --trust-plaintext-manifest, which upload takes with --incremental (#1740),
// and `cargoship resume` (#2620). create upload --resume takes none, and
// names `cargoship resume`'s (#2664).
func (w incrementalWay) trust() string {
	switch w.by {
	case "":
		return trustPlaintextHint
	case resumeByCommand: // #2620: it takes the flag
		return fmt.Sprintf("if you know the manifest is genuine (%s), run `cargoship resume %s%s --trust-plaintext-manifest`",
			plaintextGenuineWhy, shellArg(w.resumed), w.flags)
	}
	return fmt.Sprintf("%s takes no --trust-plaintext-manifest: if you know the manifest is genuine (%s), run "+
		"`cargoship resume %s --trust-plaintext-manifest`, which resumes the upload from the same local state",
		w.by, plaintextGenuineWhy, shellArg(w.resumed))
}

// trustKey is the way past the chain judgment's refusal of an encrypted
// manifest sealed under key, for a resume (#2363 review): `cargoship resume`
// with --trust-manifest-key, which it takes since #2620, named by create
// upload --resume too, which takes none (#2664). It named upload's, with
// --incremental, which needs the version's manifest as --prev-manifest. ""
// for upload, whose refusal names it as it is, and for a manifest whose key
// KMS didn't report, which the flag can't name (#2363 review 2).
func (w incrementalWay) trustKey(key string) string {
	if w.by == "" || key == "" {
		return ""
	}
	if w.by == resumeByCommand { // #2620: it takes the flag
		return fmt.Sprintf("if %s is a key of this dataset, run `cargoship resume %s%s --trust-manifest-key %s`", key,
			shellArg(w.resumed), w.flags, shellArg(key))
	}
	return fmt.Sprintf("%s takes no --trust-manifest-key: if %s is a key of this dataset, run `cargoship resume %s "+
		"--trust-manifest-key %s`, which resumes the upload from the same local state", w.by, key, shellArg(w.resumed),
		shellArg(key))
}

// encryption is refuseWeakerEncryption's way past: pass, the flag that keeps
// keep, or a full version without it.
func (w incrementalWay) encryption(pass, keep string) string {
	if w.resumed == "" {
		return passOr("upload without --incremental to store a full version")(pass, keep)
	}
	return fmt.Sprintf("a resume keeps the encryption upload %s started with, so %s, with %s %s, or without "+
		"--incremental to store a full version without it", w.resumed, w.restart(), pass, keep)
}

// unread is refuseUnreadHeadDowngrade's way past: pass, the flags that keep
// the encryption of a manifest that can't be read, or a full version.
func (w incrementalWay) unread(pass string) string {
	if w.resumed == "" {
		return fmt.Sprintf("pass %s to keep its encryption, make it readable and retry, or upload without "+
			"--incremental to store a full version", pass)
	}
	return fmt.Sprintf("make it readable and retry, or, as a resume keeps the encryption upload %s started with, %s, "+
		"with %s to keep its encryption, or without --incremental to store a full version", w.resumed, w.restart(), pass)
}

// next names the run that follows a refusal, for a step to take before it:
// the next `upload --incremental` to the destination, or, of a resumed
// upload, the command that resumes it, run again (#3166 review round 11).
func (w incrementalWay) next() string {
	if w.resumed == "" {
		return "the next `cargoship upload --incremental` to this destination"
	}
	return "you run " + w.again(w.resumed) + " again"
}

// restart is how a resume's refusal says to start a new upload instead:
// upload's --force-restart, named as a command by the resumes that take none
// of upload's flags (#1795 review round 2).
func (w incrementalWay) restart() string {
	if w.by == "" {
		return "use --force-restart to start a new upload"
	}
	return "start a new upload with `cargoship upload --force-restart`"
}

// prevFlag and prevName say where the version the upload builds on came
// from, in a refusal: upload's --prev-manifest, which the resumes that take
// none don't name (#1795 review round 2).
func (w incrementalWay) prevFlag() string {
	if w.by == "" {
		return ", --prev-manifest"
	}
	return ""
}

func (w incrementalWay) prevName() string {
	if w.by == "" {
		return "--prev-manifest's"
	}
	return "the version it builds on"
}

// full is the way past a refusal of the version's chain: a full version that
// doesn't build on it.
func (w incrementalWay) full() string {
	switch {
	case w.resumed == "":
		return "upload without --incremental to store every file as a full version that doesn't build on it"
	case w.by == resumeByCreate:
		return "run the same command without --resume to start a new upload that stores every file as a full " +
			"version that doesn't build on it"
	case w.by != "":
		return "start a new upload that stores every file as a full version that doesn't build on it with " +
			"`cargoship upload --force-restart`, without --incremental"
	}
	return "use --force-restart without --incremental to start a new upload that stores every file as a full " +
		"version that doesn't build on it (a resume keeps --incremental)"
}

// judgeIncrementalParent judges the version chain an `upload --incremental`
// builds on, prev's (the --prev-manifest), as a read of the dataset judges it
// (#1652; sync's guardedChain, #1629): a version built on a chain a read
// refuses doesn't restore, and nothing said so until a restore. prev's own
// manifest object in the destination is found with HEAD requests, and its
// ancestors are read from there. store.parent.trust is
// --trust-plaintext-manifest, which makes a refusal a note. A refusal wraps
// manifest.ErrManifestDowngrade. A chain that can't be resolved, or checked,
// is refused too (#1652 review): a version built on it might not restore the
// files it doesn't change. way says how past a refusal. It returns the chain
// it judged, newest first, for the check of its source roots (#1827): the
// part the role read when it can't read all of it (#1863 review round 2), and
// nil when it can't read prev's own manifest object.
func judgeIncrementalParent(ctx context.Context, store syncManifestStore, prev *manifest.Manifest,
	way incrementalWay) ([]*manifest.Manifest, error) {
	return judgeIncrementalParentRead(ctx, store, prev, manifest.ManifestSource{}, way)
}

// judgeIncrementalParentRead is judgeIncrementalParent for prev read from
// read, the manifest object the caller read it from, which is then judged
// as it is, for no request (guardedChainRead, #2363 review): a resume that
// reads the version it builds on read an encrypted one again.
func judgeIncrementalParentRead(ctx context.Context, store syncManifestStore, prev *manifest.Manifest,
	read manifest.ManifestSource, way incrementalWay) ([]*manifest.Manifest, error) {
	chain, err := store.guardedChainRead(ctx, prev, read, way.chain())
	if err == nil {
		return chain, nil
	}
	if errors.As(err, new(*rootedChainError)) { // #2139 review H1
		return nil, fmt.Errorf("upload refused: %w. To back up this source, %s", err, way.full())
	}
	if ue := (*manifest.UnauthenticatedManifestError)(nil); errors.As(err, &ue) {
		return nil, fmt.Errorf("upload refused: %w; %s, or %s", err, way.trust(), way.full())
	}
	if ke := (*manifest.ManifestKeyError)(nil); errors.As(err, &ke) && way.trustKey(ke.Key) != "" { // #2363 review
		return nil, fmt.Errorf("upload refused: %w. %s, or %s", err, way.trustKey(ke.Key), way.full())
	}
	if errors.Is(err, manifest.ErrManifestDowngrade) {
		return nil, fmt.Errorf("upload refused: %w. A version built on it wouldn't restore: %s", err, way.full())
	}
	// #2529 review, M1: S3 refused the read of a version under
	// /p/uploads/<id>/ (#2486). An upload without --incremental starts a
	// dataset of its own, which #2486 asked this refusal not to advise.
	if rr := (*manifest.RootedReadRefusedError)(nil); errors.As(err, &rr) && way.resumed == "" {
		return nil, fmt.Errorf("upload refused: %w. %s; or, to back up this source now, %s", err, rootedReadWays(rr),
			rootedFullNow)
	}
	// #3166 review round 10, rule H: fixing it is no way on from a version
	// the format floor refuses, whose refusal gives its own.
	fix := "fix it and retry, or "
	if floor.Refused(err) {
		fix = ""
	}
	return nil, fmt.Errorf("upload refused: %w. Until that is fixed, a version built on it might not restore the files it "+
		"doesn't change; %s%s", err, fix, way.full())
}

// uploadManifestExists reports whether upload uploadID has a final manifest,
// plaintext or encrypted, under bucket/prefix at either key layout (#1012).
func uploadManifestExists(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string) (bool, error) {
	names := []string{manifest.ManifestFileNameGZ, manifest.EncryptedManifestFileNameGZ,
		manifest.ManifestFileName, manifest.EncryptedManifestFileName}
	for _, base := range manifest.UploadsPrefixes(prefix) {
		for _, name := range names {
			key := base + uploadID + "/" + name
			_, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &bucket, Key: &key})
			if err == nil {
				return true, nil
			}
			if !manifest.IsNotFound(err) {
				return false, fmt.Errorf("head s3://%s/%s: %w", bucket, key, err)
			}
		}
	}
	return false, nil
}

// recordUploadCost records a completed upload's cost against its project budget
// so `cargoship budget status <project>` reflects real spend and persists it
// across runs (#246). Best-effort: any failure is a warning to stderr, never a
// command error — the upload has already succeeded. bytes is the upload's size:
// result.TotalBytes, or the whole upload's for a resume (#1438), and stored
// what S3 stores of it, which its storage is priced on (#1702):
// result.StoredBytes, or resumeRecordedStored for a resume. An upload
// whose objects are in several storage classes (--auto-tier) is recorded per
// class (#1497; see uploadClassUsage). location is where it is stored,
// cost.UploadLocation(bucket, prefix), which each class's accrual entry
// records (#1472). resumed is, for an upload --resume, what the upload's
// interrupted runs stored, which its entries book from the first run's
// start (#2199); nil for a new upload. It returns what the record came to
// (costOutcome).
func recordUploadCost(ctx context.Context, cmd *cobra.Command, projectID, storageClass, region, location string, result *pipeline.Result,
	bytes, stored int64, tags map[string]string, resumed *resumedRun, hold *cost.BudgetHold) costOutcome {
	// #2043 review M1: a resume's, with the early deletion of what its sweep
	// deleted (recordResumeCost). The callers record only with a project or
	// into an existing budget store, as recordCompletedCost does. #2991:
	// with the gate's hold, which a record that ran out of its bound ends at
	// once (completedCost.outOfTime).
	return recordResumeCost(ctx, cmd.ErrOrStderr(), nil, completedCost{projectID: projectID, storageClass: storageClass,
		region: region, uploadID: result.UploadID, bytes: bytes, stored: stored, objects: result.StoredObjects(),
		usage: uploadClassUsage(storageClass, result, bytes, stored), tags: tags, location: location, resumed: resumed,
		hold: hold, started: result.Started}, result) // #3011
}

// uploadClassUsage is what the budget ledger records for a completed upload:
// what it stored in each storage class (#1497). An upload whose objects are all
// in storageClass, the requested class, which is every upload without
// --auto-tier, is one entry of bytes and its stored objects (#1294). Under
// --auto-tier the chunks, or the direct files, are in the classes the tier
// selector chose, and the ledger used to price all of them as storageClass.
// Each class's storage is priced on what S3 stores in it (#1702): stored,
// for the one entry, or else the class's ClassTotal.Stored, and on its raw
// bytes where that includes an estimate (ClassTotal.Estimated, #2094 review),
// which reconcile measures. #2198: with its objects under 128 KB, where the
// run knows each object's size (pipeline.Result.SmallObjectsIn), so the
// ledger bills each at the class's minimum. It applied the minimum to the
// objects' average size, which bills a mix of small and large ones low.
func uploadClassUsage(storageClass string, result *pipeline.Result, bytes, stored int64) []cost.ClassUsage {
	requested := cargoconfig.StorageClass(storageClass)
	if requested == "" {
		requested = cargoconfig.StorageClassStandard
	}
	usage := make([]cost.ClassUsage, 0, len(result.StoredByClass))
	for class, t := range result.StoredByClass {
		u := cost.ClassUsage{StorageClass: cargoconfig.StorageClass(class), SizeBytes: t.Bytes, StoredBytes: t.Stored, Objects: t.Objects,
			Small: result.SmallObjectsIn(class)}
		if t.Estimated {
			u.StoredBytes = 0
		}
		usage = append(usage, u)
	}
	if len(usage) == 0 || len(usage) == 1 && usage[0].StorageClass == requested {
		one := cost.ClassUsage{StorageClass: requested, SizeBytes: bytes, StoredBytes: stored, Objects: result.StoredObjects()}
		// #2198: the class's small objects, where its objects and what S3
		// stores of them are the ones they are of.
		if len(usage) == 1 && usage[0].Objects == one.Objects && usage[0].StoredBytes == stored && stored > 0 {
			one.Small = usage[0].Small
		}
		return []cost.ClassUsage{one}
	}
	sort.Slice(usage, func(i, j int) bool { return usage[i].StorageClass < usage[j].StorageClass })
	return usage
}

// recordUploadOutcome assembles a metadata-only UploadOutcome from what the
// completed upload already produced — the pipeline Result and the finalized
// manifest — and appends it to the opt-in upload history (#261). It is
// best-effort: the store is a no-op unless the user opted in, and any error is
// a warning, never a command failure (the upload has already succeeded).
func recordUploadOutcome(cmd *cobra.Command, projectID, storageClass, region string, compressionLevel int, result *pipeline.Result, m *manifest.Manifest) {
	store, err := uploadHistoryStore() // #1464: the config file's location too
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  upload history not recorded: %v\n", err)
		return
	}
	if !store.Enabled() || result == nil {
		return
	}

	var throughputMBps float64
	if result.TotalTime > 0 {
		throughputMBps = float64(result.TotalBytes) / (1024 * 1024) / result.TotalTime.Seconds()
	}

	outcome := &cost.UploadOutcome{
		UploadID:         result.UploadID,
		ProjectID:        projectID,
		Timestamp:        time.Now(),
		TotalBytes:       result.TotalBytes,
		FileCount:        result.TotalFiles,
		ChunkCount:       result.TotalChunks,
		CompressionLevel: compressionLevel,
		StorageClass:     storageClass,
		Region:           region,
		Duration:         result.TotalTime,
		ThroughputMBps:   throughputMBps,
		ErrorCount:       len(result.Errors),
		Success:          result.Success,
	}

	// Prefer the finalized manifest for the measured outcomes and the chosen
	// parameters; it carries the actual compression ratio, shard count, and the
	// file list needed for the (metadata-only) type mix.
	if m != nil {
		outcome.ShardCount = m.ShardCount
		outcome.ChunkCount = m.TotalChunks
		outcome.CompressionType = m.CompressionType
		if m.CompressionLevel != 0 {
			outcome.CompressionLevel = m.CompressionLevel
		}
		outcome.CompressionRatio = m.CompressionRatio
		if m.CompressionRatio > 0 {
			outcome.CompressedBytes = int64(float64(m.TotalBytes) * m.CompressionRatio)
		}
		exts := make([]string, 0, len(m.Files))
		for _, f := range m.Files {
			exts = append(exts, strings.ToLower(strings.TrimPrefix(filepath.Ext(f.Path), ".")))
		}
		outcome.FileTypeMix = cost.FileTypeMixFromExtensions(exts)
	}
	// Without a manifest, ShardCount stays 0 (unknown) rather than misreporting.

	if err := store.Append(outcome); err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  upload history not recorded: %v\n", err)
	}
}

// formatDuration formats a duration in a human-readable way
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.0f seconds", d.Seconds())
	}
	if d < time.Hour {
		return fmt.Sprintf("%.0f minutes", d.Minutes())
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%.1f hours", d.Hours())
	}
	return fmt.Sprintf("%.1f days", d.Hours()/24)
}

// rewriteFinalManifest re-uploads a finalized manifest after a post-upload edit
// (--dvc-auto) with the rule the pipeline's own manifest upload follows (#913):
// an --encrypt-manifest upload's manifest is written encrypted, or the rewrite
// fails; it is never written in plaintext (#1001).
//
// #1853: stored is the manifest object the upload stored (the pipeline's
// StoredManifest), and the rewrite is stored only if that object is still
// there. It was written whatever was stored by then, so a balance of the
// upload in between, which stores its rebalanced manifest and deletes the
// chunks it vacated, was overwritten by a manifest that named them. When
// another command changed it, the manifest is left as that command stored
// it, and the error says so. #3150: a read that gave no ETag leaves the
// rewrite nothing to be on condition of, so it is refused, and the manifest
// is left as the upload stored it. It was a plain write, of which a warning
// said so, and it replaced a manifest another command stored since.
func rewriteFinalManifest(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient,
	m *manifest.Manifest, encryptManifest bool, stored manifest.SentObject) error {
	if encryptManifest {
		if kmsClient == nil {
			return fmt.Errorf("--encrypt-manifest is set but no KMS client is available; the manifest was not rewritten")
		}
		if m.Encryption == nil || !m.Encryption.ManifestEncrypted || m.Encryption.ManifestKMSKeyID == "" {
			return fmt.Errorf("--encrypt-manifest is set but manifest %s has no manifest encryption settings; it was not rewritten", m.UploadID)
		}
	}
	if stored.Key == "" {
		return fmt.Errorf("the object this upload stored as manifest %s isn't known, so it was not rewritten", m.UploadID)
	}
	src, ours, err := stored.Source(ctx, s3Client)
	if err != nil {
		return fmt.Errorf("read manifest %s back before rewriting it, so it was not rewritten: %w", m.UploadID, err)
	}
	if !ours {
		return manifestRewrittenSince(m.UploadID, nil)
	}
	// #3150: as balance and prune refuse it, a rewrite that can't be on
	// condition that the manifest is the one read, as when the read gave no
	// ETag, is refused before anything is sent.
	if err := src.CheckRewrite(m, encryptManifest); err != nil {
		return fmt.Errorf("manifest %s was not rewritten: %w", m.UploadID, err)
	}
	var write error
	if encryptManifest {
		write = m.UploadToS3WithEncryption(ctx, s3Client, kmsClient, true, manifest.IfUnchanged(src))
	} else {
		write = m.UploadToS3(ctx, s3Client, true, manifest.IfUnchanged(src))
	}
	if errors.Is(write, manifest.ErrManifestChanged) {
		return manifestRewrittenSince(m.UploadID, write)
	}
	return write
}

// manifestRewrittenSince is the error of a --dvc-auto rewrite of upload id's
// manifest that another command changed after the upload stored it (#1853),
// cause saying how the rewrite found it.
func manifestRewrittenSince(id string, cause error) error {
	err := fmt.Errorf("the manifest of upload %s changed after this upload stored it (another command, such as balance, "+
		"rewrote it), so it was not rewritten with the DVC stage annotations and is as that command left it; "+
		"run the upload again with --dvc-auto to store an annotated version", id)
	if cause != nil {
		err = fmt.Errorf("%w: %w", err, cause)
	}
	return err
}

// encryptionFlags are the encryption settings a resuming `upload` was given.
type encryptionFlags struct {
	kmsKeyID        string // --kms-key-id, or the config file's storage.kms_key_id
	encryptManifest bool   // --encrypt-manifest
	keySet          bool   // --kms-key-id was on the command line, even as ""
	manifestSet     bool   // --encrypt-manifest was on the command line, even as false
	configKeyID     string // the config file's storage.kms_key_id, which a run without --kms-key-id takes
}

// keySource names where f's KMS key came from, for an error message.
func (f encryptionFlags) keySource() string {
	if f.keySet {
		return "--kms-key-id " + f.kmsKeyID
	}
	return "storage.kms_key_id " + f.kmsKeyID + " in the config file"
}

// interruptedUploadOf reports whether an interrupted upload of source to
// bucket and prefix has a saved state, which a run can resume, and returns
// the state files it skipped, which couldn't be read, for the caller to warn
// of (#1906).
func interruptedUploadOf(source, bucket, prefix string) (bool, []resume.SkippedState) {
	st, skipped, err := resume.DetectInterruptedUpload(source, bucket, prefix)
	return err == nil && st != nil && !st.IsComplete(), skipped
}

// resumeDetectError is upload --resume's refusal when its look for an
// interrupted upload of source to bucket and prefix failed with err, as on a
// state directory it can't read (#2385). The run warned and started a new
// upload: every file sent again under a new ID, and the stopped upload's
// objects left in S3, named by no manifest. It exits 1, before anything is
// stored. #2390 review: its advice is by the cause, which err carries too.
func resumeDetectError(source, bucket, prefix string, err error) error {
	var fix string
	dir, derr := resume.GetStateDir()
	switch fi, serr := os.Stat(dir); {
	case derr != nil:
		fix = "Set HOME (USERPROFILE on Windows), which the resume state directory is under,"
	case serr == nil && !fi.IsDir():
		fix = fmt.Sprintf("%s is a file, not a directory: move it aside", dir)
	case errors.Is(err, fs.ErrPermission):
		fix = fmt.Sprintf("Make the resume state directory %s readable", dir)
	default:
		fix = fmt.Sprintf("Fix the resume state directory %s", dir)
	}
	return fmt.Errorf("--resume: can't look for an interrupted upload of %s to s3://%s/%s: %w. Nothing was uploaded. "+
		"%s and run it again; then `cargoship resume list` lists the saved uploads, `cargoship resume <upload-id>` "+
		"resumes one, and `cargoship resume clean` removes their states. Without --resume the run starts a new upload",
		source, bucket, prefix, err, fix)
}

// mayHideTheUpload reports whether a state file in skipped, which
// DetectInterruptedUpload couldn't read, may be the state of the upload an
// `upload --resume` is to resume, found being the readable state of its
// source and destination that it found, or nil (#2390 review). One may be
// when none was found, and when the one found completed: a later run of the
// same upload, interrupted, may have left the skipped one. And
// DetectInterruptedUpload takes the newest readable state, so one saved since
// found's last save may be a later upload of them, as --force-restart and a
// "no" at the prompt leave the stopped upload's state; and so may one whose
// file can't be looked at. One saved before is another upload's, or an
// earlier one's, and found is resumed beside it.
func mayHideTheUpload(found *resume.UploadState, skipped []resume.SkippedState) bool {
	if len(skipped) == 0 {
		return false
	}
	if found == nil || found.IsComplete() {
		return true
	}
	for _, s := range skipped {
		fi, err := os.Stat(skippedStatePath(s))
		if err != nil || !fi.ModTime().Before(found.LastSave) {
			return true
		}
	}
	return false
}

// skippedStatePath is the file of a state DetectInterruptedUpload skipped.
func skippedStatePath(s resume.SkippedState) string {
	dir, err := resume.GetStateDir()
	if err != nil {
		dir = filepath.Join("~", ".cargoship", "state") // unreachable: the look listed the directory
	}
	return filepath.Join(dir, s.UploadID+resume.StateFileExtension)
}

// resumeSkippedError is upload --resume's refusal when its look for an
// interrupted upload of source to bucket and prefix skipped state files it
// couldn't read, which may be the upload's (mayHideTheUpload), found being
// the readable state it found, or nil (#2390 review, of #2385's kind). The
// run resumed nothing, or the wrong upload: it said it was starting a new
// upload, and exited 0, or settled a completed one, which starts a new upload
// once the source changes, or resumed an earlier one. It exits 1, before
// anything is stored, naming each file; the warnings before it say why each
// was skipped. So a broken file of another upload blocks a --resume only
// while it may be this one's, until it is moved aside.
//
// #3166 review round 4: one the format floor refused is named by the floor
// (skippedStatesError).
func resumeSkippedError(source, bucket, prefix string, found *resume.UploadState, skipped []resume.SkippedState) error {
	e := &skippedStatesError{}
	for _, s := range skipped {
		if refused := resume.FloorRefusal(s.UploadID, s.Err); refused != nil {
			e.refused = append(e.refused, refused)
			continue
		}
		e.files = append(e.files, skippedStatePath(s))
	}
	e.what = fmt.Sprintf("no readable resume state of an upload of %s to s3://%s/%s was found, and %s, so any of "+
		"them may be it", source, bucket, prefix, e.these())
	switch {
	case found == nil:
	case found.IsComplete():
		e.what = fmt.Sprintf("the readable resume state of an upload of %s to s3://%s/%s is of upload %s, which "+
			"completed, and %s, so any of them may be a later upload of it to resume", source, bucket, prefix,
			found.UploadID, e.these())
	default:
		e.what = fmt.Sprintf("the readable resume state of an upload of %s to s3://%s/%s is of upload %s, last saved "+
			"%s, and %s, so any of them may be a later upload of it to resume", source, bucket, prefix, found.UploadID,
			found.LastSave.Format(time.RFC3339), e.since())
	}
	return e
}

// skippedStatesError is resumeSkippedError's refusal. #3166 review round 4:
// it named each state it skipped as one that can't be read, to fix, move
// aside or remove with `cargoship resume clean <upload-id>`, the ones the
// format floor refused included: so one a later release saved, which that
// release reads and `resume clean` keeps, was to be removed. Those are
// named by the floor now (resume.FloorRefusal), each with the way on from
// it, which for a later release's is to upgrade, and errors.Is finds the
// floor's error in it. The fix, move or removal is of the files that can't
// be read alone.
type skippedStatesError struct {
	what    string   // what the look found, and of the skipped states
	files   []string // the state files that can't be read
	refused []error  // the format floor's refusals of the rest
}

// these names the skipped states, by why each was skipped.
func (e *skippedStatesError) these() string {
	switch {
	case len(e.refused) == 0:
		return "these resume states can't be read"
	case len(e.files) == 0:
		return "the format floor refused these resume states"
	}
	return "these resume states can't be read, or the format floor refused them"
}

// since is these, of states that may have been saved since the one found.
func (e *skippedStatesError) since() string {
	switch {
	case len(e.refused) == 0:
		return "these resume states can't be read and may have been saved since"
	case len(e.files) == 0:
		return "the format floor refused these resume states, which may have been saved since"
	}
	return "these resume states can't be read, or the format floor refused them, and may have been saved since"
}

// Error names each skipped state, and the way on from it.
//
// #3166 review round 8, rule F: it states each way on from the format
// floor's refusals once (floor.List), which a way on shared by more than
// one of them follows, so the way says "as stated here", not "as its
// refusal says".
func (e *skippedStatesError) Error() string {
	refusals, after := floor.List(e.refused, len(e.refused))
	named := strings.Join(e.files, ", ")
	for _, r := range append(refusals, after...) {
		if named != "" {
			named += "; "
		}
		named += r
	}
	way := "Fix each, move it aside, or remove it with `cargoship resume clean <upload-id>`, and run it again"
	switch {
	case len(e.files) == 0:
		way = "Go on from each as stated here, and run it again"
	case len(e.refused) > 0:
		way = "Fix each that can't be read, move it aside, or remove it with `cargoship resume clean <upload-id>`; go " +
			"on from each the format floor refused as stated here; and run it again"
	}
	return fmt.Sprintf("--resume: %s: %s. Nothing was uploaded. %s; without --resume the run starts a new upload",
		e.what, named, way)
}

// Unwrap returns the format floor's refusals.
func (e *skippedStatesError) Unwrap() []error { return e.refused }

// resumeEncryption returns the KMS key and manifest encryption a resuming
// `upload` uses: the ones the interrupted upload started with (#913, #1527).
// Unset flags adopt the saved settings, so resuming an --encrypt-manifest upload
// without repeating its flags doesn't write a plaintext manifest, and resumed
// chunks keep their KMS key. Settings that would change the encryption are a
// usage error: a key or --encrypt-manifest added to an upload that started
// without it, another key, or an explicit --kms-key-id "" or
// --encrypt-manifest=false on an upload that started with it. Taking them
// stored the chunks before the resume and after it under different encryption
// within one upload.
func resumeEncryption(state *resume.UploadState, f encryptionFlags) (string, bool, error) {
	return resumeEncryptionOr(state, f, "or use --force-restart to start a new upload")
}

// resumeEncryptionOr is resumeEncryption for a command whose refusals name
// restart, how it starts a new upload instead (#1624: create upload has no
// --force-restart).
func resumeEncryptionOr(state *resume.UploadState, f encryptionFlags, restart string) (string, bool, error) {
	return resumeEncryptionNamed(state, f, restart, state.KMSKeyID)
}

// resumeEncryptionNamed is resumeEncryptionOr whose refusals name the key
// state was started with only as named, "" to name none (#2846 review): for
// a state a completed upload's final manifest records alone, with no local
// resume state of the upload that records the key too (startedKey). Its
// refusals named the key that manifest's content records as the one to
// resume with, which whoever stored the manifest chose. Unnamed, they say to
// resume with the key it was started with, which its data is stored under.
func resumeEncryptionNamed(state *resume.UploadState, f encryptionFlags, restart, named string) (string, bool,
	error) {
	started, withKey := "--kms-key-id "+named, "with --kms-key-id "+named
	same := "the same key, written as it was then (" + named + ": an alias, key ID or ARN of the same key counts as another)"
	unshown := ""
	if state.KMSKeyID != "" && named == "" {
		started, withKey = "a KMS key", "with the key it was started with, passed as --kms-key-id"
		same = "the key it was started with, written as it was then (an alias, key ID or ARN of the same key counts as " +
			"another)"
		unshown = ". " + unshownKeyAdvice("The key it was started with is", "its final manifest",
			"this machine's resume state of the upload doesn't record it")
	}
	switch {
	case state.KMSKeyID == "" && f.kmsKeyID != "" && !f.keySet:
		// #1624 review: a key from the config file isn't dropped by leaving
		// out --kms-key-id; an empty one overrides it.
		return "", false, fmt.Errorf("%w: upload %s was started without a KMS key, and %s would encrypt only the chunks "+
			"stored from now on; resume it with --kms-key-id \"\", which overrides the config file, to store the rest "+
			"without a key as it started, %s", ErrUsage, state.UploadID, f.keySource(), restart)
	case state.KMSKeyID == "" && f.kmsKeyID != "":
		return "", false, fmt.Errorf("%w: upload %s was started without a KMS key, and %s would encrypt only the chunks "+
			"stored from now on; resume it without the key, %s", ErrUsage, state.UploadID, f.keySource(), restart)
	case state.KMSKeyID != "" && f.kmsKeyID == "" && f.keySet:
		return "", false, fmt.Errorf("%w: upload %s was started with %s, and --kms-key-id \"\" would store the "+
			"rest without it; resume it without the flag, %s%s", ErrUsage, state.UploadID, started, restart, unshown)
	case state.KMSKeyID != "" && f.kmsKeyID != "" && f.kmsKeyID != state.KMSKeyID && !f.keySet:
		// #1624 review: the key came from storage.kms_key_id, which leaving
		// out --kms-key-id doesn't drop, so the refusal names the flag that
		// overrides it.
		return "", false, fmt.Errorf("%w: upload %s was started with %s, and %s names another; resume it %s, which "+
			"overrides the config file, %s%s", ErrUsage, state.UploadID, started, f.keySource(), withKey, restart, unshown)
	case state.KMSKeyID != "" && f.kmsKeyID != "" && f.kmsKeyID != state.KMSKeyID:
		// #1624 review: the key is compared as written, so an alias, key ID
		// or ARN of the same key is refused too; the refusal says so. Round
		// 3: leaving out --kms-key-id takes the upload's key only when
		// storage.kms_key_id doesn't name another.
		take := ", or without --kms-key-id to take it"
		if f.configKeyID != "" && f.configKeyID != state.KMSKeyID {
			take = ""
		}
		return "", false, fmt.Errorf("%w: upload %s was started with %s, not %s; resume it with %s%s, %s%s",
			ErrUsage, state.UploadID, started, f.keySource(), same, take, restart, unshown)
	case !state.EncryptManifest && f.encryptManifest:
		return "", false, fmt.Errorf("%w: upload %s was started without --encrypt-manifest; resume it without the flag, %s",
			ErrUsage, state.UploadID, restart)
	case state.EncryptManifest && f.manifestSet && !f.encryptManifest:
		return "", false, fmt.Errorf("%w: upload %s was started with --encrypt-manifest, and --encrypt-manifest=false would "+
			"write its manifest in plaintext; resume it without the flag, %s", ErrUsage, state.UploadID, restart)
	case state.EncryptManifest && state.KMSKeyID == "":
		return "", false, fmt.Errorf("upload %s was started with --encrypt-manifest but its saved state has no KMS key", state.UploadID)
	}
	return state.KMSKeyID, state.EncryptManifest, nil
}

// resumeIncremental checks that `upload --resume` resumes the interrupted
// upload st as the version it started as (#1623): a full upload without
// --incremental, and an incremental one with --incremental and the manifest of
// the version it builds on as --prev-manifest (prev, nil without
// --incremental). The partial manifest the resume continues records the
// version's parent, and the final manifest keeps it, while the change set and
// the parent check came from this run's flags. So a full upload resumed with
// --incremental was recorded with no parent and only some of its files, and an
// incremental one resumed on another --prev-manifest chained to the version it
// started on while the check watched the other. A disagreement is a usage
// error. A state saved before the settings were recorded (#1011) isn't
// checked.
//
// #1623 review: an upload started incremental is one whose state records a
// parent or the incremental sync type; one that records the type and no
// parent can't be checked, so it isn't resumed. And an interrupted `cargoship
// sync` saves its state under the same key, with the files it deleted since
// its parent. `upload --resume` doesn't carry them, so it recorded the version
// without their deletions and a restore brought them back: that state is
// `cargoship resume`'s, which does.
func resumeIncremental(st *resume.UploadState, incremental bool, prev *manifest.Manifest) error {
	if st == nil || st.Settings == nil {
		return nil
	}
	if n := len(st.Settings.DeletedPaths); n > 0 {
		return fmt.Errorf("%w: upload %s was started by `cargoship sync`, as a version that records %d file(s) deleted "+
			"since the one it builds on, and `upload --resume` would record it without those deletions, so a restore "+
			"would bring the files back; resume it with `cargoship resume %s`, or use --force-restart to start a new upload",
			ErrUsage, st.UploadID, n, shellArg(st.UploadID))
	}
	parent := st.Settings.PreviousUploadID
	startedIncremental := parent != "" || st.Settings.SyncType == manifest.SyncTypeIncremental
	switch {
	case !startedIncremental && incremental:
		return fmt.Errorf("%w: upload %s was started as a full upload, and --incremental would resume it as a version "+
			"that builds on another; resume it without --incremental and --prev-manifest, or use --force-restart to "+
			"start a new incremental upload", ErrUsage, st.UploadID)
	case !startedIncremental:
		return nil
	case parent == "":
		return fmt.Errorf("%w: upload %s was started with --incremental, and its resume state doesn't record the version "+
			"it builds on, so it can't be resumed as that version; use --force-restart to start a new upload", ErrUsage, st.UploadID)
	case !incremental:
		return fmt.Errorf("%w: upload %s was started with --incremental, as a version that builds on upload %s; resume it "+
			"with --incremental and upload %s's manifest as --prev-manifest, or with `cargoship resume %s`, or use "+
			"--force-restart to start a new upload", ErrUsage, st.UploadID, parent, parent, shellArg(st.UploadID))
	}
	if prev.UploadID != parent {
		return fmt.Errorf("%w: upload %s was started with --incremental on upload %s, and --prev-manifest is upload %s; "+
			"resume it with upload %s's manifest as --prev-manifest, or with `cargoship resume %s`, or use "+
			"--force-restart to start a new upload", ErrUsage, st.UploadID, parent, prev.UploadID, parent, shellArg(st.UploadID))
	}
	return nil
}

// nothingToResume is the failure of an `upload --resume --incremental` of
// upload uploadID whose change set, against prevUploadID, is now empty
// (#1623 review): the files it was uploading are as they were in that version
// again, so what it stored is no version's. It exited 0 as "No changes" and
// left the upload's objects and resume state behind, so every later run found
// it again. Its state is removed; its objects are named for `cargoship
// delete`, which refuses an upload that stored something too recently to be
// told from a running one, so the message says how long to wait (#1628
// review). gone is how many of the files it was uploading the source no
// longer has (#1959 review round 3): an incremental upload records no
// deletion, so they are no change either, and the message says so. With
// none of them there the resume is refused instead (nothingLeftError).
func nothingToResume(bucket, prefix, uploadID, prevUploadID string, gone int) error {
	root := fmt.Sprintf("s3://%s/%s%s", bucket, manifest.UploadsPrefix(prefix), uploadID)
	as := "the files it was uploading are as they were"
	if gone > 0 {
		as = fmt.Sprintf("the files it was uploading that the source still has are as they were, and an incremental "+
			"upload records no deletion of the %d %s the source no longer has", gone, plural(gone, "file", "files"))
	}
	what := fmt.Sprintf("upload %s, the upload this run resumes, has nothing left to upload: nothing has changed since "+
		"upload %s, the version it builds on, so %s. It isn't recorded as a version", uploadID, prevUploadID, as)
	del := fmt.Sprintf("Delete what it stored with `cargoship delete %s` once %d minutes have passed since its partial "+
		"manifest was saved (%d since it stored anything, if it saved none): delete refuses an upload that may still "+
		"be running", shellArg(root), int(interruptedQuietPeriod/time.Minute), int(orphanQuietPeriod/time.Minute))
	if err := resume.DeleteState(uploadID); err != nil {
		return fmt.Errorf("%s, and its resume state couldn't be removed: %w. %s", what, err, del)
	}
	return fmt.Errorf("%s, and its resume state was removed, so the next run uploads afresh. %s", what, del)
}

// autoTierMayArchive reports whether --auto-tier, as configured by sel, can store
// data in GLACIER or DEEP_ARCHIVE: it is on, and --tier-max doesn't cap it at
// STANDARD or STANDARD_IA. Those two classes have no restore delay, so only the
// archive classes need the cost confirmation (#168, #1014).
func autoTierMayArchive(sel *pipeline.StorageTierSelector) bool {
	if sel == nil || !sel.Enabled {
		return false
	}
	switch sel.MaxTier {
	case types.StorageClassStandard, types.StorageClassStandardIa:
		return false
	}
	return true
}

// isInteractive reports whether in can answer a prompt: a terminal, or a reader
// a caller set with cmd.SetIn (a test's scripted answer). A file that isn't a
// terminal (a pipe, /dev/null, a cron job's stdin) can't (#1242).
func isInteractive(in io.Reader) bool {
	f, ok := in.(*os.File)
	if !ok {
		return true
	}
	return term.IsTerminal(int(f.Fd()))
}

// confirmAutoTier prints what --auto-tier will do and reads a y/N answer from in
// (#168). It returns an error unless the answer is yes. Every upload path,
// chunked (#1054) and direct (#1014), stores data in the class the selector
// picks, so the warning is for --auto-tier with either --tier-strategy.
func confirmAutoTier(in io.Reader, out io.Writer, sel *pipeline.StorageTierSelector, strategy string) error {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format, a...) }
	p("\n⚠️  --auto-tier: COST IMPLICATIONS WARNING\n")
	p("══════════════════════════════════════════\n")
	p("\n--auto-tier stores each chunk (each file, in direct mode) in a storage class\n")
	p("chosen from how long ago its files were last accessed. It can write GLACIER and\n")
	p("DEEP_ARCHIVE objects, which can't be read until they are restored.\n")
	if strategy == "tier-aware" {
		p("--tier-strategy tier-aware groups files by tier first, so more data lands in the colder classes.\n")
	}
	p("\n📦 STANDARD (accessed within %d days):\n", sel.HotDays)
	p("   • No minimum duration\n")
	p("   • Free retrieval\n")
	p("   • Immediate access\n")
	p("\n📦 STANDARD_IA (not accessed for %d days):\n", sel.HotDays)
	p("   • 30-day minimum storage duration\n")
	p("   • $0.01/GB retrieval fee\n")
	p("   • Immediate access\n")
	p("\n🧊 GLACIER (not accessed for %d days):\n", sel.ColdDays)
	p("   • 90-day minimum storage duration (early deletion penalty applies)\n")
	p("   • $0.01/GB retrieval fee\n")
	p("   • 3-5 hour retrieval time (standard)\n")
	p("   • Best for: Data accessed <1x per year\n")
	p("\n❄️  DEEP_ARCHIVE (not accessed for %d days):\n", sel.ArchiveDays)
	p("   • 180-day minimum storage duration (early deletion penalty applies)\n")
	p("   • $0.02/GB retrieval fee\n")
	p("   • 12 hour retrieval time (standard)\n")
	p("   • Best for: Compliance/long-term archives accessed <1x per 5 years\n")
	if sel.MaxTier != "" {
		p("\n--tier-max caps every object at %s.\n", sel.MaxTier)
	}
	p("\n💡 Important:\n")
	p("   • Frequent access can negate storage savings due to retrieval fees\n")
	p("   • Ensure 6+ month retention to avoid early deletion penalties\n")
	p("   • Total cost = storage + retrieval + data transfer\n")
	p("   • --tier-max STANDARD_IA keeps everything immediately readable\n")
	p("\n📚 More info: https://cargoship.app/guides/features/tiering\n")
	p("\nDo you understand these cost implications and wish to proceed? [y/N]: \n")

	line, _ := bufio.NewReader(in).ReadString('\n') // no answer reads as "no"
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		p("✓ Proceeding with --auto-tier\n")
		return nil
	}
	return fmt.Errorf("--auto-tier cancelled by user (use --yes to skip this prompt, or --tier-max STANDARD_IA to keep data out of the archive classes)")
}

// uploadNextStep is one "Next steps" line printed after a successful upload.
type uploadNextStep struct {
	label   string
	command string
}

// uploadNextSteps returns the follow-up commands upload suggests. Each one must
// run as printed (#994: list rejected the URL form it was given here).
func uploadNextSteps(bucket, prefix, uploadID string) []uploadNextStep {
	u := shellArg(uploadURL(bucket, prefix, uploadID))
	return []uploadNextStep{
		// #1449: --deep reads the data; plain verify checks the manifest only.
		{label: "Verify upload:", command: "cargoship verify " + u + " --deep"},
		{label: "View info:", command: "cargoship info " + u},
		{label: "List files:", command: "cargoship list " + u},
	}
}

// uploadSteps are the steps an upload whose cost is recorded takes next, as
// its flags ask: dvcAuto for --dvc-auto, dvcFiles for --generate-dvc-files,
// into dvcDir (--dvc-output-dir), or source, the directory uploaded, when
// that is "", and metrics for --prometheus-addr. url is the upload's.
type uploadSteps struct {
	dvcAuto, dvcFiles, metrics bool
	dvcDir, source, url        string
}

// uploadStepsLeft names the steps s that a run stopped once its cost was
// recorded left untaken (#2754 review), each with the command that takes it
// later, where one does, for warnStoppedAfterRecord.
func uploadStepsLeft(s uploadSteps) []string {
	var left []string
	if s.dvcAuto {
		left = append(left, "its DVC stage annotations (--dvc-auto), which no command adds to a stored upload")
	}
	if s.dvcFiles {
		dir := s.dvcDir
		if dir == "" {
			dir = s.source
		}
		left = append(left, fmt.Sprintf("its .dvc files (--generate-dvc-files), which `cargoship dvc export %s %s` "+
			"writes", shellArg(s.url), shellArg(dir)))
	}
	if s.metrics {
		left = append(left, "its completion in the Prometheus metrics (--prometheus-addr)")
	}
	// The opt-in upload history (#261, recordUploadOutcome).
	if store, err := uploadHistoryStore(); err == nil && store.Enabled() {
		left = append(left, "its record in the upload history")
	}
	return left
}

// skippedStepsError is why an upload whose run a signal stopped once its
// cost was recorded exits 1 (#2754 review, round 3, 4): it left untaken
// steps it was asked for, --dvc-auto's and --generate-dvc-files's, which
// exit 1 when they fail (#2213). It exited 0, with the success JSON, so a
// script took the run for whole. Steps names each by its flag, as --json's
// skipped_steps does. The steps the run takes as it can, the Prometheus
// metrics and the upload history, exit 0 when they fail, and their being
// left untaken does too, as the warning says.
type skippedStepsError struct {
	Signal os.Signal
	Steps  []string
}

func (e *skippedStepsError) Error() string {
	return fmt.Sprintf("%s stopped the run before %s, which it was asked for, as the warning above says",
		signalName(e.Signal), strings.Join(e.Steps, " and "))
}

// skippedSteps is the skippedStepsError of the steps s asks for that a run
// sig stopped once its cost was recorded left untaken, nil for none.
func skippedSteps(sig os.Signal, s uploadSteps) error {
	var steps []string
	if s.dvcAuto {
		steps = append(steps, "--dvc-auto")
	}
	if s.dvcFiles {
		steps = append(steps, "--generate-dvc-files")
	}
	if len(steps) == 0 {
		return nil
	}
	return &skippedStepsError{Signal: sig, Steps: steps}
}

// directObjectsStored is how many objects a direct upload stored, one per
// file (#1310): counted from its manifest, else the run's file count.
func directObjectsStored(m *manifest.Manifest, result *pipeline.Result) int64 {
	if n, _ := m.DirectObjects(); n > 0 {
		return int64(n)
	}
	return result.TotalFiles
}

// directTuning is what directTuningRefusal judges upload's direct-mode
// tuning flags against: --direct-upload, --force-direct-upload,
// --direct-upload=false (noDirect), --encrypt-manifest, --incremental, the
// chunk flags set (chunkFlagsSet), and whether the run may resume an
// upload (resume: --resume, or an interrupted upload of the source found).
type directTuning struct {
	directUpload, forceDirect, noDirect, encryptManifest, incremental, resume bool
	chunkFlags                                                                []string
}

// directTuningRefusal refuses upload's direct-mode tuning flags where they
// can't apply (#2895), as a chunk flag is refused in direct mode (#1461):
// --direct-upload-workers sizes direct mode, and --direct-upload-threshold-mb
// its automatic choice. Each was accepted and dropped there without a word.
//
// Direct mode isn't used under --direct-upload=false or --encrypt-manifest,
// nor beside a chunk flag on an upload that isn't --incremental: the flag
// packs the tree into chunks, and a resume of a direct upload refuses it.
// An --incremental of a dataset whose versions are direct objects keeps
// direct mode beside a chunk flag (#1798 review round 1), so the workers may
// be used there. --direct-upload and --force-direct-upload choose direct
// mode outright, so there is no automatic choice for the threshold to shape;
// the workers are used.
//
// A value of 0 asks for nothing these contradict: workers 0 is the default,
// and threshold 0 turns only the automatic choice off, which each of them
// leaves off too (#1243 pins --direct-upload over threshold 0). Where the
// mode is found only at run time, as an incremental's from its dataset or a
// resume's from its upload, the flags are left as they were.
//
// #3027: but threshold 0 leaves nothing to choose direct mode but
// --direct-upload, --force-direct-upload or a resume of a direct upload, so
// beside the workers and none of those it packs every file into chunks, as
// --direct-upload=false does: the workers were accepted, and used nowhere.
// An incremental's dataset doesn't keep it direct past threshold 0, which
// chooses the mode outright there (the mode switch in upload's RunE).
func directTuningRefusal(cmd *cobra.Command, d directTuning) error {
	workers, _ := cmd.Flags().GetInt("direct-upload-workers")
	threshold, _ := cmd.Flags().GetInt("direct-upload-threshold-mb")
	thresholdSet := cmd.Flags().Changed("direct-upload-threshold-mb") && threshold != 0
	thresholdZero := cmd.Flags().Changed("direct-upload-threshold-mb") && threshold == 0
	var set []string
	if cmd.Flags().Changed("direct-upload-workers") && workers != 0 {
		set = append(set, fmt.Sprintf("--direct-upload-workers %d", workers))
	}
	if thresholdSet {
		set = append(set, fmt.Sprintf("--direct-upload-threshold-mb %d", threshold))
	}
	if len(set) == 0 {
		return nil
	}
	var packs, or string
	switch {
	case d.noDirect:
		packs = "--direct-upload=false packs every file into chunks"
	case d.encryptManifest:
		packs = "--encrypt-manifest packs every file into chunks"
	case len(d.chunkFlags) > 0 && !d.incremental:
		packs = fmt.Sprintf("%s %s chunks, so every file is packed into chunks",
			strings.Join(d.chunkFlags, ", "), shapesVerb(d.chunkFlags))
	case thresholdZero && !d.directUpload && !d.forceDirect && !d.resume: // #3027
		packs, or = "--direct-upload-threshold-mb 0 turns its automatic choice off", ", or give --direct-upload"
	}
	if packs != "" {
		verb, them := "tunes", "it"
		if len(set) > 1 {
			verb, them = "tune", "them"
		}
		return fmt.Errorf("%w: %s %s direct mode, and %s, so direct mode isn't used; leave %s off%s",
			ErrUsage, strings.Join(set, ", "), verb, packs, them, or)
	}
	if thresholdSet && (d.directUpload || d.forceDirect) {
		var forced []string
		if d.directUpload {
			forced = append(forced, "--direct-upload")
		}
		if d.forceDirect {
			forced = append(forced, "--force-direct-upload")
		}
		verb := "chooses"
		if len(forced) > 1 {
			verb = "choose"
		}
		return fmt.Errorf("%w: --direct-upload-threshold-mb %d is the largest tree direct mode is chosen for automatically, "+
			"and %s %s it outright, so the threshold isn't used; give one", ErrUsage, threshold, strings.Join(forced, " and "), verb)
	}
	return nil
}

// plannedDirectUpload reports whether the upload cfg configures will store
// each file as its own object, for the configuration it prints (#1632). An
// explicit or resumed direct upload will; an automatic choice is the
// pipeline's own, for the workload est, the shard estimate, counted.
// Without est, or for a resume whose transfer mode the pipeline finds from
// the objects stored (unknownMode), it says no, and the chunked path's lines
// are printed, as before.
func plannedDirectUpload(cfg *pipeline.PipelineConfig, root string, est *pipeline.CalculationResult, unknownMode bool) bool {
	switch {
	case !cfg.UseRealS3:
		return false
	case cfg.EnableDirectUpload || cfg.ForceDirectUpload:
		return true
	case est == nil || unknownMode:
		return false
	}
	direct, err := pipeline.PlanDirectUploadFor(cfg, root, est.FileCount, est.RawSize)
	return err == nil && direct
}
