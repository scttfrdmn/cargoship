package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/migration"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// NewMigrateCmd creates the migrate command
func NewMigrateCmd() *cobra.Command {
	var (
		region           string
		tempDir          string
		keepTemp         bool
		deleteOriginal   bool
		shardCount       int
		compressionLevel int
		storageClass     string
		kmsKeyID         string // #1459
		dryRun           bool
		quiet            bool
		skipValidation   bool
		projectID        string // #1249
		ignoreBudget     bool   // #1249
	)

	cmd := &cobra.Command{
		Use:   "migrate SOURCE_ARCHIVE DESTINATION",
		Short: "Convert a single tar.zst archive in S3 into a sharded CargoShip upload",
		Long: `Download a traditional tar.zst archive from S3 and re-upload its files
as a CargoShip upload: compressed chunks spread over shards (S3 prefixes),
with a manifest.

The migrate command:
1. Downloads the traditional archive from S3
2. Extracts files to a temporary location, and stops once the blocks its
   files take pass 90% of the free space there (an archive's size says
   nothing of what it decodes to). On ext2, ext3 and ext4, which have a
   fixed number of inodes, and on a type migrate doesn't know that reports
   some free, it also stops once the files, directories and symlinks it
   creates pass 90% of the free inodes there; on ext2, ext3 and ext4 with
   none free, it refuses. Elsewhere (XFS, btrfs, ZFS, APFS, HFS+, NTFS),
   and on a type it doesn't know, each file, directory, symlink and hard
   link counts at least 4 KiB. It may refuse on a filesystem that stores
   tiny files inline (btrfs, ZFS); point --temp-dir elsewhere. A file's
   content counts in blocks of the filesystem's allocation unit, and 4 KiB
   at least: the cluster on Windows, but for a remote drive; on Linux,
   statfs's f_frsize for ext4, XFS, btrfs, FAT, exFAT, NTFS (ntfs3), f2fs
   and tmpfs; on macOS, statfs's f_bsize for APFS, HFS+, FAT and exFAT.
   Any other type (NFS, CIFS/SMB, WebDAV, FUSE), and any on the BSDs,
   counts 4 KiB blocks, so a FUSE-mounted exFAT or NTFS with larger
   clusters, and ext4 with bigalloc, which reports its block, not its
   cluster, take more per small file than it counts: leave room for that
   there
3. Re-uploads them as compressed, sharded chunks
4. Generates a manifest for selective extraction
5. Optionally deletes the original archive

Where the temp dir's filesystem reports no bytes free, migrate refuses before
it extracts anything (#2800). One that reports no size at all, as a FUSE mount
whose filesystem doesn't answer statfs does, has no known free space: migrate
warns and extracts with no byte limit there, as where the free space can't be
read.

It always packs into chunks, whatever the archive's size. upload and sync
store a small tree's files as one object each (direct mode); migrate re-packs
an archive, so it never does.

Examples:
  # Migrate archive with default settings
  cargoship migrate s3://bucket/archive.tar.zst s3://bucket/dataset-sharded

  # Migrate and delete original
  cargoship migrate s3://bucket/archive.tar.zst s3://bucket/dataset-sharded --delete-original

  # Dry run to estimate migration
  cargoship migrate s3://bucket/archive.tar.zst s3://bucket/dataset-sharded --dry-run

  # Custom temp directory and shard count
  cargoship migrate s3://bucket/archive.tar.zst s3://bucket/dataset-sharded \
    --temp-dir /mnt/fast-ssd --shard-count 16

  # Keep temp files for debugging
  cargoship migrate s3://bucket/archive.tar.zst s3://bucket/dataset-sharded --keep-temp
`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sourceArchive := args[0]
			destination := args[1]
			if err := validateCompressionLevel(compressionLevel); err != nil {
				return err
			}
			// #1463: these were found by the migrator, the shard count only
			// after the source had been read, and exited 1.
			if _, err := migration.ParseS3URL(sourceArchive); err != nil {
				return fmt.Errorf("%w: invalid SOURCE_ARCHIVE %q: %w", ErrUsage, sourceArchive, err)
			}
			dest, err := migration.ParseS3URL(destination)
			if err != nil {
				return fmt.Errorf("%w: invalid DESTINATION %q: %w", ErrUsage, destination, err)
			}
			if err := rootDetourPrefix("DESTINATION", destination, dest.Key, "s3://"+dest.Bucket); err != nil {
				return err // #2095 item 4
			}
			if shardCount < 1 || shardCount > 100 {
				return fmt.Errorf("%w: --shard-count must be 1-100, got %d", ErrUsage, shardCount)
			}
			// #1532: the config file's storage.default_storage_class is the
			// --storage-class default, as in upload and sync (#989); migrate
			// ignored it, so the re-uploaded data went out in STANDARD.
			settings := userSettings()
			if storageClass, err = writerStorageClass(cmd, storageClass, settings); err != nil {
				return err
			}

			// #1459: the config file's storage.kms_key_id is the --kms-key-id
			// default, and security.require_encryption refuses a migration
			// without a key, as in upload and sync (#989). migrate ignored
			// both, so the re-uploaded data went out under the bucket's
			// default encryption and the command exited 0.
			if !cmd.Flags().Changed("kms-key-id") && settings.KMSKeyID != "" {
				kmsKeyID = settings.KMSKeyID
			}
			if err := requireEncryption(settings, kmsKeyID, "migrate"); err != nil {
				return err
			}

			// Load AWS configuration (#986: --region, else AWS_REGION / the
			// profile, else the destination bucket's region).
			// #2314: the command's context, so a caller can cancel the
			// migration (main's is Background).
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			destBucket, destPrefix, _ := parseS3URL(destination)
			cfg, err := loadAWSConfig(ctx, region, destBucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}

			// Create S3 client
			s3Client := newS3Client(cfg)

			// Create migration request
			req := &migration.MigrateRequest{
				SourceArchive:  sourceArchive,
				Destination:    destination,
				Region:         cfg.Region,
				TempDir:        tempDir,
				KeepTemp:       keepTemp,
				DeleteOriginal: deleteOriginal,
				ShardCount:     shardCount,
				// #1038: an override, as in upload and sync (#316); 0, the
				// default, is content-aware.
				CompressionLevel: compressionLevel,
				StorageClass:     storageClass,
				KMSKeyID:         kmsKeyID, // #1459
				DryRun:           dryRun,
				Quiet:            quiet,
				SkipValidation:   skipValidation,
			}

			// Handle dry run mode
			if dryRun {
				return handleDryRun(ctx, cmd.ErrOrStderr(), s3Client, req)
			}

			// Create migrator with progress callback
			migratorConfig := &migration.MigratorConfig{
				S3Client: s3Client,
			}

			if !quiet {
				migratorConfig.ProgressCallback = displayProgress
			}

			// #1249: the pre-write cap gate upload has (#629). migrate made no
			// budget call, so it ran past every project and global cap. The
			// extracted size is checked before anything is uploaded. A budget
			// store that can't be loaded refuses the migration (#1078);
			// --ignore-budget skips the check.
			if err := refuseFilePolicies(userSettings(), "migrate", storageClass); err != nil { // #2318: --ignore-budget too
				return err
			}
			var costMgr *cost.Manager
			// #2880: the gate's reservation, if it made one, ended as the
			// command returns: released after the record, or left for a
			// resume (endBudgetHold).
			budget := &migrateBudget{warn: cmd.ErrOrStderr(), storageClass: cargoconfig.StorageClass(storageClass), region: cfg.Region,
				projectID: projectID, keepTemp: keepTemp, location: cost.UploadLocation(destBucket, destPrefix)}
			defer budget.end()
			gate := newGateContext(ctx) // #2754 review, round 3
			defer gate.stop()
			if !ignoreBudget {
				if costMgr, err = loadBudgetGate(gate.ctx, cmd.ErrOrStderr(), "migrate"); err != nil {
					return err
				}
				if costMgr != nil {
					budget.mgr = costMgr
					budget.hook(migratorConfig)
				}
			}

			migrator := migration.NewMigrator(migratorConfig)

			// Display migration start
			if !quiet {
				termsafe.Println("🚢 CargoShip Migration")
				termsafe.Println("====================")
				termsafe.Printf("Source:      %s\n", sourceArchive)
				termsafe.Printf("Destination: %s\n", destination)
				termsafe.Printf("Shards:      %d\n", shardCount)
				if req.CompressionLevel != 0 {
					termsafe.Printf("Compression: zstd level %d\n", req.CompressionLevel)
				} else {
					termsafe.Println("Compression: zstd, content-aware level per chunk")
				}
				termsafe.Println()
			}

			// Perform migration. #2314: SIGINT or SIGTERM stops it as it stops
			// upload (#1244): the upload keeps what it stored, saves its
			// partial manifest and resume state, aborts its open multipart
			// uploads, the extracted files are removed (unless --keep-temp),
			// and migrate exits 130 or 143. It caught neither, so a signal
			// killed it mid-run and left the extraction directory behind.
			runCtx, caughtSignal, stopSignals := signalHandler(ctx)
			budget.run = runCtx // #2991: the gate's hold's end, after a signal
			result, err := migrator.Migrate(runCtx, req)
			// #2710: the handler is held until what the migration stored is
			// recorded, below (holdSignals), as upload's is. A migration
			// that saw the signal's cancellation finds it caught now.
			sig := caughtSignal()
			if stoppedBySignal(sig, err) {
				stopSignals()
				return newMigrateInterruptedError(sig, err)
			}
			// As it failed on its own (#2038 review). A migration whose upload
			// completed stops once its cost is recorded, below, as upload
			// does (#2754 review).
			var said os.Signal
			if sig != nil && !migrationStored(result, err) {
				warnMigrateSignal(cmd.ErrOrStderr(), sig, result, err)
				said = sig
			}
			migrateErr := err
			held := holdSignals(caughtSignal, stopSignals, said, func(late os.Signal) {
				warnMigrateSignal(cmd.ErrOrStderr(), late, result, migrateErr)
			})
			defer held.end()
			if u := unconfirmedMigration(err); u != nil {
				return u // #2314 review
			}
			if err != nil {
				return fmt.Errorf("migration failed: %w", err)
			}

			// #1249: record what the migration stored, under the rule upload
			// and sync follow: with --project, or into an existing budget store.
			// The upload is in S3 even if --delete-original was then refused.
			// #2275: each chunk billed at its class's minimum, where the run
			// knows each one's size (MigrateResult.SmallObjects); it was billed
			// on their average size, which bills a mix of sizes low.
			recorded := costUntracked
			if result.UploadID != "" {
				// #2754 review, round 2: under runCtx, as upload's record is.
				recorded = recordCompletedCost(runCtx, cmd.ErrOrStderr(), costMgr, completedCost{
					projectID: projectID, storageClass: storageClass, region: cfg.Region,
					uploadID: result.UploadID, bytes: result.BytesUploaded, stored: result.StoredBytes, objects: result.ObjectsStored,
					usage: []cost.ClassUsage{{StorageClass: cargoconfig.StorageClass(storageClass), SizeBytes: result.BytesUploaded,
						StoredBytes: result.StoredBytes, Objects: result.ObjectsStored, Small: result.SmallObjects}},
					location: cost.UploadLocation(destBucket, destPrefix), gate: gate, hold: budget.hold, completed: true, started: result.UploadStarted, // #3011
				})
			}
			// #2710: recorded. #2754 review: a signal caught since the
			// migration stops it here, as upload's does, said once, without
			// the summary. Its errors, as a kept original, and its exit code
			// are its own.
			late := held.release()
			if late != nil && result.UploadID != "" {
				warnStoppedAfterRecord(cmd.ErrOrStderr(), late, result.UploadID, recorded, nil)
			} else if late != nil {
				warnMigrateSignal(cmd.ErrOrStderr(), late, result, nil) // no upload, so nothing recorded
			}

			// Display result
			if !quiet && late == nil {
				displayResult(result, sourceArchive, destination)
			}

			// #2320: errors, on stderr. They were "Warnings:" on stdout,
			// among the results.
			if len(result.Errors) > 0 {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "\n❌ Errors:")
				for _, err := range result.Errors {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "  • %v\n", err)
				}
			}

			return migrateFailure(result, sourceArchive, destination)
		},
	}

	// Flags
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().StringVar(&tempDir, "temp-dir", "", "Temporary directory for extraction, which stops once the extracted files' blocks (the filesystem's allocation unit, 4 KiB at least) pass 90% of its free space, or, on ext2, ext3, ext4 and a type migrate doesn't know, its entries pass 90% of the free inodes (default: OS temp)")
	cmd.Flags().BoolVar(&keepTemp, "keep-temp", false, "Keep temporary files after migration")
	cmd.Flags().BoolVar(&deleteOriginal, "delete-original", false, "Delete original archive after successful migration")
	cmd.Flags().IntVar(&shardCount, "shard-count", 8, "Number of shards (S3 prefixes) to spread chunks over (1-100)")
	cmd.Flags().IntVar(&compressionLevel, "compression-level", 0, compressionLevelFlagHelp) // #1254
	cmd.Flags().StringVar(&storageClass, "storage-class", "STANDARD", "S3 storage class (STANDARD, INTELLIGENT_TIERING, GLACIER_IR, DEEP_ARCHIVE); the config file's storage.default_storage_class, when set, replaces this default")
	cmd.Flags().StringVar(&kmsKeyID, "kms-key-id", "",
		"AWS KMS key ID or ARN: the migrated data and manifest stored with SSE-KMS; default: the config file's storage.kms_key_id")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Estimate migration without performing it")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "Disable progress display")
	cmd.Flags().BoolVar(&skipValidation, "skip-validation", false, "Skip pre-flight validation checks")
	// #1249: the budget options upload has.
	cmd.Flags().StringVar(&projectID, "project", "",
		"Project ID the migration's volume and cost count against ('cargoship budget set <project>'); empty = the global ceiling only")
	cmd.Flags().BoolVar(&ignoreBudget, "ignore-budget", false,
		"Skip the pre-upload budget/volume cap check, including the refusal when the budget store can't be loaded (#1249, #1078)")

	return cmd
}

// migrateInterruptedError is a migration that SIGINT or SIGTERM stopped
// (#2314). It unwraps to the *InterruptedError, so it exits 130 or 143.
// UploadID is the upload the signal stopped, or "" when it came before the
// upload started, which stores nothing. tempDir is where --keep-temp kept
// the extracted files, "" when they were removed. state says what became of
// the upload's local resume state once its files were removed. manifest is
// set when the signal stopped the write of the upload's final manifest,
// which S3 may yet store (#3160): the files and the state are kept, and the
// way on is `cargoship resume`.
type migrateInterruptedError struct {
	*InterruptedError
	tempDir  string
	state    string
	manifest bool
}

// newMigrateInterruptedError is the error of a migration that sig stopped,
// which failed with err.
func newMigrateInterruptedError(sig os.Signal, err error) error {
	e := &migrateInterruptedError{InterruptedError: &InterruptedError{Signal: sig}}
	var kept *migration.KeptFilesError
	if errors.As(err, &kept) {
		e.tempDir = kept.Dir
	}
	var stopped *migration.InterruptedUploadError
	if errors.As(err, &stopped) {
		e.UploadID = stopped.UploadID
		// #3160: a resume finishes the upload whose manifest S3 may yet
		// store, so its state is kept, as the migrator keeps its files.
		e.manifest = stopped.Manifest != nil
		if e.tempDir == "" && !e.manifest {
			e.state = dropSourcelessState(stopped.UploadID)
		}
	}
	return e
}

// dropSourcelessState removes the local resume state of upload id, whose
// source, the extracted files, the migration removed (#2314 review): no
// resume can read them, and `cargoship delete` doesn't remove a local state,
// so `resume list` offered the upload as resumable for ever. It returns what
// to tell the user, as a clause that follows "it can't be resumed".
func dropSourcelessState(id string) string {
	if err := resume.DeleteState(id); err != nil {
		return fmt.Sprintf(", but its local resume state couldn't be removed (%v): `cargoship resume clean %s` "+
			"removes it", err, shellArg(id))
	}
	return ", and its local resume state is removed with them"
}

// Error names the signal, what is kept, and the way on.
func (e *migrateInterruptedError) Error() string {
	name := signalName(e.Signal)
	if e.UploadID == "" {
		if e.tempDir != "" {
			return fmt.Sprintf("migration interrupted by %s before it stored anything: --keep-temp kept the extracted "+
				"files in %s, and the original archive is kept. Run the same command again to migrate it, which "+
				"extracts it again, and remove %s", name, e.tempDir, e.tempDir)
		}
		return fmt.Sprintf("migration interrupted by %s before it stored anything: the extracted files are removed, and "+
			"the original archive is kept. Run the same command again to migrate it", name)
	}
	if e.manifest {
		return fmt.Sprintf("migration interrupted by %s as it wrote the final manifest of upload %s, which S3 may yet "+
			"store: the upload keeps what it stored, its partial manifest and its local resume state, the extracted "+
			"files are kept, and the original archive is kept. %s", name, e.UploadID, resumeTheMigration(e.UploadID,
			e.tempDir))
	}
	if e.tempDir != "" {
		return fmt.Sprintf("migration interrupted by %s: upload %s keeps what it stored, its partial manifest and its "+
			"local resume state, and the original archive is kept. --keep-temp kept the extracted files in %s: run "+
			"`cargoship resume %s` to finish the upload from them, or run the same command again to migrate the "+
			"archive afresh, and `cargoship delete` upload %s", name, e.UploadID, e.tempDir, shellArg(e.UploadID), e.UploadID)
	}
	return fmt.Sprintf("migration interrupted by %s: upload %s keeps what it stored and its partial manifest, and the "+
		"original archive is kept. The extracted files it uploads from are removed, so it can't be resumed%s. Run the "+
		"same command again to migrate the archive afresh, and `cargoship delete` upload %s to remove what it stored",
		name, e.UploadID, e.state, e.UploadID)
}

// unconfirmedMigration is the error of a migration, which failed with err,
// whose upload's final manifest may or may not be stored (#1622), or nil.
// #2314 review: it said "pipeline completed with errors: 1 errors", so a
// re-run stored the archive again as a second upload.
//
// #3136 review, round 1: the way on is `cargoship resume`, which deletes
// nothing: it writes the manifest from the extracted files the migration
// kept, KeepTemp or not (migration.KeptFilesError), if it isn't stored, and
// says the upload already completed if it is. Without --keep-temp the files
// were removed, and the way on was to verify the upload, and if it wasn't
// stored, `cargoship delete` it. A manifest S3 got and didn't answer can be
// stored after the read found nothing at its key (#3136), and it then named
// what the delete removed.
func unconfirmedMigration(err error) error {
	var u *migration.UnconfirmedUploadError
	if !errors.As(err, &u) {
		return nil
	}
	var dir string
	var kept *migration.KeptFilesError
	if errors.As(err, &kept) {
		dir = kept.Dir
	}
	return fmt.Errorf("migration failed: %w. The original archive is kept, and so is the upload's local resume "+
		"state. %s", err, resumeTheMigration(u.UploadID, dir))
}

// resumeTheMigration is the way on from a migration whose upload, id, may
// have its final manifest stored, or may yet (#3136 review, #3160): the
// extracted files, in dir ("" when it isn't known), and the resume state are
// kept, and `cargoship resume`, which deletes nothing, finishes the upload.
// A delete of the upload removed what a manifest S3 stored after it names.
func resumeTheMigration(id, dir string) string {
	remove := "the extracted files"
	if dir != "" {
		remove = dir
	}
	return fmt.Sprintf("Run `cargoship resume %s`: it writes the manifest from the kept files if it isn't stored, and "+
		"if it is, says the upload already completed, which it then is. Then remove %s. Don't delete the upload: S3 "+
		"may still store its manifest, which then names what the delete removed. Running the migration again "+
		"instead stores the archive as a second upload", shellArg(id), remove)
}

// Unwrap returns the *InterruptedError, whose exit code is 130 for SIGINT and
// 143 for SIGTERM.
func (e *migrateInterruptedError) Unwrap() error { return e.InterruptedError }

// migrationStored reports whether a migration that ended with result and err
// stored its upload, which stands.
func migrationStored(result *migration.MigrateResult, err error) bool {
	return err == nil && result != nil && result.UploadID != ""
}

// warnMigrateSignal warns on w of sig, which reached a migration that ended
// with result and err without stopping it (#2038 review): after its upload
// completed, which stands, or as it failed on its own, whose error is
// reported.
func warnMigrateSignal(w io.Writer, sig os.Signal, result *migration.MigrateResult, err error) {
	if migrationStored(result, err) {
		warnLateSignal(w, sig, result.UploadID)
		return
	}
	warnSignalOnFailure(w, sig, "the migration")
}

// handleDryRun handles dry-run mode. The costs are priced by
// commandCalculator (#1443), so a price taken from the built-in table says so
// on stderr.
func handleDryRun(ctx context.Context, stderr io.Writer, s3Client *s3.Client, req *migration.MigrateRequest) error {
	termsafe.Println("🔍 Dry Run Mode - Estimating Migration")
	termsafe.Println("======================================")
	termsafe.Println()

	// Parse source to get location
	source, err := migration.ParseS3URL(req.SourceArchive)
	if err != nil {
		return fmt.Errorf("invalid source URL: %w", err)
	}

	// Create migrator for estimation
	calc := commandCalculator(ctx, stderr, req.Region)
	migrator := migration.NewMigrator(&migration.MigratorConfig{
		S3Client: s3Client,
		Pricer:   calc,
	})

	// Get estimate
	estimate, err := migrator.EstimateMigration(ctx, req, source)
	if err != nil {
		return fmt.Errorf("estimation failed: %w", err)
	}

	// Display estimate
	termsafe.Printf("📦 Source Archive\n")
	termsafe.Printf("  Size: %s (compressed)\n", humanize.Bytes(uint64(estimate.SourceArchiveSize)))
	termsafe.Printf("  Estimated Uncompressed: %s\n", humanize.Bytes(uint64(estimate.EstimatedUncompressedSize)))
	termsafe.Println()

	termsafe.Printf("💾 Disk Space\n")
	termsafe.Printf("  Required: %s\n", humanize.Bytes(uint64(estimate.TempDiskSpaceRequired)))
	// The #2800 review: a filesystem with no size, or whose free space can't
	// be read, has no free space to show (the reason is among the warnings).
	switch {
	case estimate.DiskSpaceUnknown != "" && estimate.CanProceed:
		termsafe.Printf("  Available: unknown\n")
		termsafe.Printf("  Status: ⚠️  Unknown, extracted with no byte limit\n")
	case estimate.DiskSpaceUnknown != "":
		termsafe.Printf("  Available: can't be read\n")
		termsafe.Printf("  Status: ❌ Unknown\n")
	case estimate.AvailableDiskSpace >= estimate.TempDiskSpaceRequired:
		termsafe.Printf("  Available: %s\n", humanize.Bytes(uint64(estimate.AvailableDiskSpace)))
		termsafe.Printf("  Status: ✅ Sufficient\n")
	default:
		termsafe.Printf("  Available: %s\n", humanize.Bytes(uint64(estimate.AvailableDiskSpace)))
		termsafe.Printf("  Status: ❌ Insufficient\n")
	}
	termsafe.Println()

	termsafe.Printf("🔧 Sharding\n")
	termsafe.Printf("  Shards: %d\n", estimate.EstimatedShards)
	termsafe.Printf("  Estimated Chunks: ~%d\n", estimate.EstimatedChunks)
	termsafe.Println()

	termsafe.Printf("💰 Estimated Costs\n")
	termsafe.Printf("  Storage class: %s\n", estimate.StorageClass)
	termsafe.Printf("  Prices: %s\n", priceSourceSummary(calc.PriceSources()))
	if contractConfigured() {
		termsafe.Printf("  Net of your contract pricing (cost_control.pricing)\n")
	}
	termsafe.Printf("  Download: $%.4f\n", estimate.EstimatedDownloadCost)
	termsafe.Printf("  Upload: $%.4f\n", estimate.EstimatedUploadCost)
	termsafe.Printf("  Storage (monthly): $%.4f\n", estimate.EstimatedStorageCost)
	termsafe.Printf("  Total (one-time): $%.4f\n", estimate.EstimatedDownloadCost+estimate.EstimatedUploadCost)
	termsafe.Println()

	termsafe.Printf("⏱️  Estimated Duration\n")
	termsafe.Printf("  Time: %v\n", estimate.EstimatedDuration.Round(time.Second))
	termsafe.Println()

	// Display warnings
	if len(estimate.Warnings) > 0 {
		termsafe.Println("⚠️  Warnings:")
		for _, warning := range estimate.Warnings {
			termsafe.Printf("  • %s\n", warning)
		}
		termsafe.Println()
	}

	// Display conclusion
	if estimate.CanProceed {
		termsafe.Println("✅ Migration can proceed")
		termsafe.Println("\nRun without --dry-run to perform the migration")
	} else {
		termsafe.Println("❌ Migration cannot proceed")
		termsafe.Println("\nResolve the issues above before attempting migration")
		return fmt.Errorf("migration cannot proceed")
	}

	return nil
}

// displayProgress displays migration progress. Each line starts with \r,
// which redraws it, so it is written to rawStdout, with the migrator's
// message made terminal-safe (#2815).
func displayProgress(update migration.ProgressUpdate) {
	switch update.Phase {
	case migration.PhaseValidation:
		_, _ = fmt.Fprintf(rawStdout(), "\r🔍 %s...                           ", termsafe.String(update.Message))

	case migration.PhaseExtraction:
		if update.BytesProcessed > 0 {
			throughput := update.ThroughputBytesPerSec / (1024 * 1024) // MB/s
			_, _ = fmt.Fprintf(rawStdout(), "\r📥 Extracting: %s | %s | %.1f MB/s     ",
				humanize.Comma(update.FilesProcessed),
				humanize.Bytes(uint64(update.BytesProcessed)),
				throughput)
		} else {
			_, _ = fmt.Fprintf(rawStdout(), "\r📥 %s...                           ", termsafe.String(update.Message))
		}

	case migration.PhaseUpload:
		if update.TotalBytes > 0 {
			percent := float64(update.BytesProcessed) / float64(update.TotalBytes) * 100
			throughput := update.ThroughputBytesPerSec / (1024 * 1024) // MB/s
			_, _ = fmt.Fprintf(rawStdout(), "\r📤 Uploading: %.1f%% | %s / %s | %.1f MB/s     ",
				percent,
				humanize.Bytes(uint64(update.BytesProcessed)),
				humanize.Bytes(uint64(update.TotalBytes)),
				throughput)
		} else {
			_, _ = fmt.Fprintf(rawStdout(), "\r📤 %s...                           ", termsafe.String(update.Message))
		}

	case migration.PhaseCleanup:
		_, _ = fmt.Fprintf(rawStdout(), "\r🧹 %s...                           ", termsafe.String(update.Message))

	case migration.PhaseComplete:
		// #1045: no checkmark here. The migrator reports this phase whether or
		// not the migration succeeded; displayResult gives the verdict.
		_, _ = fmt.Fprintf(rawStdout(), "\r%s                              \n", termsafe.String(update.Message))
	}
}

// displayResult displays the migration result
func displayResult(result *migration.MigrateResult, sourceArchive, destination string) {
	termsafe.Println()
	// #1045: this printed "Migration Complete!" before Success was checked.
	if result.Success {
		termsafe.Println("✅ Migration Complete!")
		termsafe.Println("=====================")
	} else {
		termsafe.Println("⚠️  Migration incomplete")
		termsafe.Println("========================")
	}
	termsafe.Println()

	termsafe.Printf("📊 Summary\n")
	termsafe.Printf("  Files Migrated:    %s\n", humanize.Comma(result.FilesUploaded))
	termsafe.Printf("  Data Size:         %s (uncompressed)\n", humanize.Bytes(uint64(result.BytesUploaded)))
	termsafe.Printf("  Shards Created:    %d\n", result.ShardsCreated)
	termsafe.Printf("  Chunks Created:    %s\n", humanize.Comma(int64(result.ChunksCreated)))
	if result.CompressionRatio > 0 {
		termsafe.Printf("  Compression Ratio: %.2fx\n", result.CompressionRatio)
	}
	termsafe.Printf("  Duration:          %v\n", result.Duration.Round(time.Second))
	termsafe.Printf("    • Extraction:    %v\n", result.ExtractionTime.Round(time.Second))
	termsafe.Printf("    • Upload:        %v\n", result.UploadTime.Round(time.Second))
	termsafe.Println()

	termsafe.Printf("📍 Original Archive\n")
	termsafe.Printf("  Location: %s\n", sourceArchive)
	if result.OriginalArchiveDeleted {
		termsafe.Printf("  Status:   🗑️  Deleted\n")
	} else if result.OriginalDeleteRefused != "" {
		// #911: --delete-original was asked for, but deleting would lose data.
		termsafe.Printf("  Status:   ⛔ Kept, NOT deleted: %s\n", result.OriginalDeleteRefused)
	} else {
		termsafe.Printf("  Status:   ⚠️  Preserved (use --delete-original to remove)\n")
	}
	termsafe.Println()

	termsafe.Printf("📍 New Upload\n")
	// The upload's URL, the form verify, list and download take. The next
	// steps used to pass the manifest object's URL, which they parse as upload
	// ID "<id>/manifest.json.gz".
	upload := result.UploadID
	if parsedDest, err := migration.ParseS3URL(destination); err == nil {
		upload = "s3://" + parsedDest.Bucket + "/" + manifest.UploadsPrefix(parsedDest.Key) + result.UploadID
	}
	termsafe.Printf("  Location: %s\n", upload)
	termsafe.Printf("  Manifest: %s\n", result.ManifestLocation)
	termsafe.Printf("  Shards:   %s\n", shardsLine(result.ShardIDs))
	termsafe.Println()

	// Note: Temp directory cleanup is handled by the migrator based on --keep-temp flag

	termsafe.Printf("💡 Next Steps\n")
	termsafe.Printf("  • Verify migration: cargoship verify %s --deep\n", shellArg(upload)) // #1449: reads the data
	termsafe.Printf("  • List files:       cargoship list %s\n", shellArg(upload))
	termsafe.Printf("  • Download files:   cargoship download %s ./restored\n", shellArg(upload))
	termsafe.Println()
}

// shardsLine is migrate's report of ids, the shards the new upload's chunks
// are in (#1798 review round 1). It said "shard-0 through shard-N" for
// N+1 = --shard-count, whatever the upload made.
func shardsLine(ids []int) string {
	switch {
	case len(ids) == 0:
		return "none (no chunks)"
	case len(ids) == 1:
		return fmt.Sprintf("1 (shard-%d)", ids[0])
	case ids[0] == 0 && ids[len(ids)-1] == len(ids)-1:
		return fmt.Sprintf("%d (shard-0 through shard-%d)", len(ids), len(ids)-1)
	}
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = fmt.Sprintf("shard-%d", id)
	}
	return fmt.Sprintf("%d (%s)", len(ids), strings.Join(names, ", "))
}

// migrateFailure is the error a migration that isn't a Success exits 1 with,
// nil for one that is.
func migrateFailure(result *migration.MigrateResult, sourceArchive, destination string) error {
	if result.Success {
		return nil
	}
	if result.OriginalDeleteRefused != "" {
		return fmt.Errorf("migration uploaded the data but kept the original archive: %s", result.OriginalDeleteRefused)
	}
	// #2320 review: the delete of the original failed, and the run exited 0.
	if result.OriginalDeleteFailed != "" {
		return fmt.Errorf("migration stored %s as upload %s under %s, but the original archive wasn't deleted: %s. "+
			"The migration itself is complete; once `cargoship verify --deep` of the upload passes, delete the original "+
			"yourself", sourceArchive, result.UploadID, destination, result.OriginalDeleteFailed)
	}
	// #1766: the upload left files out, and recorded the rest.
	for _, e := range result.Errors {
		var left *pipeline.SkippedFilesError
		if errors.As(e, &left) {
			return fmt.Errorf("migration stored the archive's other files: %w", left)
		}
	}
	return fmt.Errorf("migration completed with errors")
}

// migrateBudget is migrate's pre-write budget gate (#1249) and its
// reservation (#2880), through the migrator's hooks (hook): the gate once
// the archive is extracted, the reservation named for the upload the
// migrator makes, and marked by what its run stored (#2880 review).
type migrateBudget struct {
	warn         io.Writer
	mgr          *cost.Manager
	projectID    string
	storageClass cargoconfig.StorageClass
	region       string
	// keepTemp is --keep-temp's: the extracted files are kept, so a
	// `cargoship resume` of the upload can finish it from them. Without it
	// they are removed as migrate returns, so its upload can't be resumed
	// (#2880 review, round 3). location is where the upload is stored.
	keepTemp bool
	location string
	// hold is the gate's reservation, nil for none.
	hold *cost.BudgetHold
	// run is the migration's run context, from signalHandler: a stop signal
	// that cancels it bounds hold's final writes (boundBudgetHolds, #2991).
	// nil before the run.
	run context.Context
}

// hook sets cfg's hooks to b's: BeforeUpload gates, UploadStarting names the
// reservation for the migrator's upload, so a `cargoship resume` of it from
// the files --keep-temp kept replaces it, and UploadRan marks it by what the
// upload's run stored. Without --keep-temp the reservation is marked as one
// no resume can settle (BudgetHold.Unresumable), so its ways on are to
// delete what it stored and release it.
func (b *migrateBudget) hook(cfg *migration.MigratorConfig) {
	cfg.BeforeUpload = b.beforeUpload
	cfg.UploadStarting = func(uploadID string) {
		if !b.keepTemp {
			b.hold.Unresumable(b.location)
		}
		nameBudgetHold(b.warn, b.hold, uploadID)
	}
	cfg.UploadRan = func(result *pipeline.Result) { ranBudgetHold(b.warn, b.hold, result, b.location) }
}

// beforeUpload is the gate on the extracted archive (MigratorConfig.BeforeUpload).
// A gate again ends the first, whose upload hasn't run: it stored nothing,
// so its reservation is released, not left.
func (b *migrateBudget) beforeUpload(ctx context.Context, extractedBytes, objects int64, members pipeline.ArchiveMembers) error {
	load := budgetLoad{sizeGB: float64(extractedBytes) / (1024 * 1024 * 1024), objects: objects, members: members,
		location: b.location} // #3018
	b.end()
	var err error
	b.hold, err = enforceBudgetCaps(ctx, b.warn, b.mgr, b.projectID, b.storageClass, b.region, load)
	boundBudgetHolds(b.run, b.hold) // #2991
	return err
}

// end ends b's reservation (endBudgetHold), as migrate returns.
func (b *migrateBudget) end() { endBudgetHold(b.warn, b.hold) }
