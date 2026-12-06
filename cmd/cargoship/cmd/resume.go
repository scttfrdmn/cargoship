package cmd

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// NewResumeCmd creates the 'resume' command for managing resumable uploads
func NewResumeCmd() *cobra.Command {
	var ignoreBudget bool // #991
	cmd := &cobra.Command{
		Use:   "resume [upload-id]",
		Short: "Manage resumable uploads",
		Long: `Manage resumable uploads including listing, resuming, and cleaning up old states.

The resume command allows you to:
- List all resumable uploads with their progress
- Resume a specific interrupted upload by ID
- Clean up old state files to free disk space

Examples:
  # List all resumable uploads
  cargoship resume list

  # Resume a specific upload
  cargoship resume 20261201-a1b2c3d4

  # Clean up state files older than 24 hours
  cargoship resume clean --older-than 24h

  # Clean up all completed uploads
  cargoship resume clean --completed

State files are stored in ~/.cargoship/state/
Each state file contains upload progress, configuration, and file hashes.
`,
		// resume's own argument is an upload ID, so an argument that names no
		// subcommand isn't an unknown command (#1461's group check).
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}

			// Direct resume by upload ID
			uploadID := args[0]
			fmt.Printf("🔄 Resuming upload: %s\n\n", uploadID)

			// Load state
			state, err := resume.LoadState(uploadID)
			if err != nil {
				return fmt.Errorf("failed to load upload state: %w", err)
			}

			// Display upload info
			displayUploadInfo(state)

			if state.IsComplete() {
				fmt.Println("\n✅ This upload already completed — nothing to resume.")
				return nil
			}

			// #1459: security.require_encryption, which upload and sync enforce
			// (#989), was ignored here, so an upload started without a key was
			// finished without one.
			if err := requireResumeEncryption(userSettings(), state); err != nil {
				return err
			}

			// #991: the pre-write cap gate upload has (#629), on what is left to
			// upload, against the upload's own project. resume had none.
			ctx := context.Background()
			projectID := ""
			if state.Settings != nil {
				projectID = state.Settings.ProjectID
			}
			var costMgr *cost.Manager
			if !ignoreBudget {
				if costMgr, err = loadBudgetGate(ctx, cmd.ErrOrStderr(), "resume"); err != nil {
					return err
				}
				remaining := state.TotalBytes - state.CompletedBytes
				if remaining < 0 {
					remaining = 0
				}
				// #1294: the files left are one object each if the upload stores
				// them directly. The plan needs no clients.
				var objects int64
				var classes []cargoconfig.StorageClass
				if costMgr != nil {
					cfg := newResumePipelineConfig(state, nil, nil)
					objects = gateObjects(ctx, cfg, state.SourceDir, int(max(state.TotalFiles-state.CompletedFiles, 0)))
					// #1607: the state restores --auto-tier, so the rest can land in
					// any class it reaches, priced at the dearest as upload's is (#1443).
					classes = autoTierClasses(cfg.TierSelector)
				}
				load := budgetLoad{sizeGB: float64(remaining) / (1024 * 1024 * 1024), objects: objects, classes: classes}
				if err := enforceBudgetCaps(ctx, costMgr, projectID, cargoconfig.StorageClass(state.StorageClass), state.Region, load); err != nil {
					return err
				}
			}

			// Rebuild the S3 client and pipeline from the saved state, in resume
			// mode: the pipeline downloads the S3 partial manifest for this upload
			// ID and skips every chunk already uploaded, transferring only the rest.
			httpConfig := cargoconfig.DefaultHTTPTransportConfig()
			s3Client, err := cargoconfig.GetOrCreateS3Client(ctx, state.Bucket, state.Region, fileProfile(userSettings()), httpConfig) // #989
			if err != nil {
				return fmt.Errorf("failed to create S3 client: %w", err)
			}

			// #913: an --encrypt-manifest upload resumes encrypted, which needs KMS.
			var kmsClient *kms.Client
			if state.EncryptManifest {
				if state.KMSKeyID == "" {
					return fmt.Errorf("upload %s was started with --encrypt-manifest but its saved state has no KMS key", state.UploadID)
				}
				awsCfg, err := loadAWSConfig(ctx, state.Region, state.Bucket)
				if err != nil {
					return fmt.Errorf("failed to load AWS config for KMS: %w", err)
				}
				kmsClient = newKMSClient(awsCfg, s3Client, state.Bucket)
			}

			fmt.Printf("\n🔄 Resuming — already-uploaded chunks will be skipped.\n\n")
			pipe, err := pipeline.NewPipeline(newResumePipelineConfig(state, s3Client, kmsClient))
			if err != nil {
				return fmt.Errorf("failed to create pipeline: %w", err)
			}
			// #1628: SIGINT or SIGTERM stops the run as it stops upload's (#1244):
			// it keeps what it stored and saves the partial manifest. It ran on a
			// context nothing cancelled, so a signal killed it mid-run. A resumed
			// run doesn't save the local state (the pipeline saves it only for a
			// run that isn't a resume), so that stays as the first run left it.
			runCtx, caughtSignal, stopSignals := cancelOnSignal(ctx)
			result, err := pipe.Run(runCtx, state.SourceDir)
			stopSignals()
			sig := caughtSignal()
			if interruptedRun(sig, result, err) {
				return &resumeInterruptedError{&InterruptedError{Signal: sig, UploadID: state.UploadID}}
			}
			if sig != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  %s arrived after upload %s completed; the upload is complete\n",
					signalName(sig), state.UploadID)
			}
			if err != nil {
				return fmt.Errorf("resume failed: %w", err)
			}
			if !result.Success {
				// #1622: the pipeline doesn't print an unconfirmed manifest's
				// error, so this one isn't hidden behind the line below.
				if u := unconfirmedManifest(result); u != nil {
					return fmt.Errorf("%w. Run cargoship resume %s again: it writes the manifest if it isn't stored, "+
						"and refuses with \"already completed\" if it is, and the upload is then complete", u, uploadID)
				}
				return resumeFailure(cmd.ErrOrStderr(), uploadID, result) // #1628
			}
			// #991: an interrupted upload records no cost, so the completed upload
			// is recorded whole, as upload would have. #1607: per class, as upload
			// records it (#1497): the state restores --auto-tier, and result counts
			// the chunks the interrupted runs stored too. And with its --tag values.
			bytes := resumedUploadBytes(pipe.GetManifest(), max(state.TotalBytes, result.TotalBytes))
			var tags map[string]string
			if state.Settings != nil {
				tags = state.Settings.Tags
			}
			recordCompletedCost(ctx, cmd.ErrOrStderr(), costMgr, completedCost{
				projectID: projectID, storageClass: state.StorageClass, region: state.Region,
				uploadID: state.UploadID, objects: result.StoredObjects(), bytes: bytes,
				usage: uploadClassUsage(state.StorageClass, result, bytes), tags: tags,
			})
			fmt.Printf("✅ Upload %s resumed and completed.\n", uploadID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&ignoreBudget, "ignore-budget", false,
		"Skip the pre-resume budget/volume cap check, including the refusal when the budget store can't be loaded (#991, #1078)")

	// Add subcommands
	cmd.AddCommand(newResumeListCmd())
	cmd.AddCommand(newResumeCleanCmd())

	return cmd
}

// newResumeListCmd creates the 'resume list' subcommand
func newResumeListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List all resumable uploads",
		Long: `List all resumable uploads with their current progress.

Displays:
- Upload ID and status
- Source directory and S3 destination
- Progress (files and bytes completed)
- Time since upload started
- Estimated completion (if applicable)

State files are read from ~/.cargoship/state/
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			states, err := resume.ListStates()
			if err != nil {
				return fmt.Errorf("failed to list upload states: %w", err)
			}

			if len(states) == 0 {
				fmt.Println("No resumable uploads found")
				fmt.Println("\nState files are stored in ~/.cargoship/state/")
				return nil
			}

			fmt.Printf("Found %d resumable upload(s):\n\n", len(states))

			for i, state := range states {
				fmt.Printf("[%d] %s\n", i+1, state.UploadID)
				displayUploadInfo(state)
				fmt.Println()
			}

			return nil
		},
	}

	return cmd
}

// newResumeCleanCmd creates the 'resume clean' subcommand
func newResumeCleanCmd() *cobra.Command {
	var (
		olderThan      string
		cleanCompleted bool
	)

	cmd := &cobra.Command{
		Use:   "clean",
		Short: "Clean up old or completed upload states",
		Long: `Remove old state files to free up disk space.

By default, cleans up state files older than 24 hours.
Use --completed to remove only fully completed uploads, whatever their age.
Use --older-than to specify a custom age threshold. Give one or the other.

Examples:
  # Clean states older than 24 hours (default)
  cargoship resume clean

  # Clean states older than 1 week
  cargoship resume clean --older-than 168h

  # Clean only completed uploads
  cargoship resume clean --completed

State files are stored in ~/.cargoship/state/
Each file is typically 10-50 KB.
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var maxAge time.Duration
			var err error

			// #1464: --completed removes every completed state whatever its
			// age, so --older-than was ignored with it.
			if cleanCompleted && olderThan != "" {
				return fmt.Errorf("%w: --completed and --older-than each choose which states to remove; give one", ErrUsage)
			}
			if olderThan != "" {
				maxAge, err = parseAge(olderThan)
				if err != nil {
					return fmt.Errorf("%w: --older-than: %w", ErrUsage, err)
				}
			} else {
				maxAge = 24 * time.Hour // Default: 24 hours
			}

			fmt.Printf("🧹 Cleaning up upload states...\n")
			if cleanCompleted {
				fmt.Printf("   Removing: Completed uploads\n")
			} else {
				fmt.Printf("   Removing: States older than %s\n", maxAge)
			}
			fmt.Println()

			if cleanCompleted {
				// Clean only completed uploads
				count, err := cleanCompletedStates()
				if err != nil {
					return fmt.Errorf("failed to clean completed states: %w", err)
				}
				fmt.Printf("✅ Removed %d completed upload state(s)\n", count)
			} else {
				// Clean by age
				count, err := resume.CleanupOldStates(maxAge)
				if err != nil {
					return fmt.Errorf("failed to clean old states: %w", err)
				}
				fmt.Printf("✅ Removed %d old upload state(s)\n", count)
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&olderThan, "older-than", "", "Clean states older than duration (e.g., 24h, 7d, 168h)")
	cmd.Flags().BoolVar(&cleanCompleted, "completed", false, "Clean only completed uploads")

	return cmd
}

// resumeFailure is the error of a resume whose upload failed (#1628): it said
// only "resume did not complete successfully", and dropped the errors that
// said why. The first five are listed on warn, as upload lists them, and the
// error carries the first. A failed resume keeps what it stored and its
// state, so running it again continues it.
func resumeFailure(warn io.Writer, uploadID string, result *pipeline.Result) error {
	if len(result.Errors) == 0 {
		return fmt.Errorf("resume of upload %s did not complete, and reported no error", uploadID)
	}
	_, _ = fmt.Fprintf(warn, "\n❌ Resume failed\n   Errors: %d\n", len(result.Errors))
	for i, err := range result.Errors {
		if i == 5 {
			_, _ = fmt.Fprintf(warn, "   ... and %d more errors\n", len(result.Errors)-5)
			break
		}
		_, _ = fmt.Fprintf(warn, "   • %v\n", err)
	}
	return fmt.Errorf("resume of upload %s failed with %d error(s), the first: %w. What it stored and its state are kept: "+
		"fix the cause and run `cargoship resume %s` again", uploadID, len(result.Errors), result.Errors[0], uploadID)
}

// resumeInterruptedError is a `cargoship resume` that SIGINT or SIGTERM
// stopped (#1628). It unwraps to the *InterruptedError, so it exits 130 or
// 143, and names the command that continues it.
type resumeInterruptedError struct{ *InterruptedError }

// Error names the signal, and the command that continues the resume.
func (e *resumeInterruptedError) Error() string {
	return fmt.Sprintf("resume of upload %s interrupted by %s: the chunks stored so far and the resume state are kept; "+
		"run `cargoship resume %s` to continue it", e.UploadID, signalName(e.Signal), e.UploadID)
}

// Unwrap returns the *InterruptedError, whose exit code is 130 for SIGINT and
// 143 for SIGTERM.
func (e *resumeInterruptedError) Unwrap() error { return e.InterruptedError }

// requireResumeEncryption enforces the config file's security.require_encryption
// for `resume` (#1459). A resume stores the rest of the upload under the key the
// upload started with, which the saved state records; it can't take a new one,
// since the chunks already stored would stay unencrypted under a manifest that
// says otherwise. So an upload started without a key is refused, and has to be
// started again with one.
func requireResumeEncryption(s *config.FileSettings, state *resume.UploadState) error {
	err := requireEncryption(s, state.KMSKeyID, "resume")
	if err == nil || s.SSEDisabled {
		return err
	}
	return fmt.Errorf("%w: %s sets security.require_encryption, and upload %s was started without a KMS key, "+
		"so resuming it would store the rest unencrypted too; start it again with a key "+
		"('cargoship upload SOURCE s3://BUCKET/PREFIX --kms-key-id KEY --force-restart')",
		ErrUsage, s.Path, state.UploadID)
}

// displayUploadInfo displays formatted information about an upload state
// newResumePipelineConfig rebuilds a pipeline config from a saved UploadState in
// resume mode (#119). It reuses the prior run's UploadID as both UploadID and
// ResumeUploadID, so the pipeline downloads that upload's S3 partial manifest
// (#157) and skips every chunk already marked UploadedAt — transferring only the
// remainder. Extracted so the resume wiring is unit-testable (the cobra RunE
// closure is not). #1011: the upload's recorded settings (per-file checksums,
// frame size, compression and shard settings, exclusions, change set, dataset
// chain, writer, project, dedup, auto-tier) are restored with
// pipeline.ApplyUploadSettings; a state saved before they were recorded gets the
// upload command's defaults.
func newResumePipelineConfig(state *resume.UploadState, s3Client *s3.Client, kmsClient *kms.Client) *pipeline.PipelineConfig {
	shardCount := state.ShardCount
	if shardCount <= 0 {
		shardCount = 8
	}
	// #1038: the archive defaults every upload command shares;
	// ApplyUploadSettings below restores the interrupted upload's own. Cleanup on
	// failure stays off for a resume, as before.
	cfg := pipeline.DefaultUploadConfig()
	cfg.ScannerWorkers = 2
	cfg.ArchiverWorkers = 4
	cfg.UploaderWorkers = 4

	cfg.S3Bucket = state.Bucket
	cfg.S3Prefix = state.Prefix
	cfg.S3Region = state.Region
	cfg.S3StorageClass = state.StorageClass
	cfg.KMSKeyID = state.KMSKeyID // #946: S3SSEKMSKeyId was never read
	// #913: resumed uploads kept the data key but dropped manifest encryption,
	// so an --encrypt-manifest upload resumed into a plaintext manifest.
	cfg.EncryptManifest = state.EncryptManifest

	cfg.S3Client = s3Client
	cfg.SourcePath = state.SourceDir

	cfg.ShardCount = shardCount
	// #904: the interrupted run's chunk size, so the re-scan groups files the
	// same way and matching chunks can be skipped (0 = adaptive, as before).
	// #1492: only when the run applied it. A state saved before v0.51.0
	// records create upload's --chunk-size-mb (200 by default), which nothing
	// read, so that run was adaptive and its resume must be too.
	if state.ChunkSizeFixed {
		cfg.ForceChunkSizeMB = state.ChunkSizeMB
	}
	cfg.ArchiveBufferSize = 100
	cfg.EnablePartialManifest = true

	// #119: resume the prior upload — reuse its ID so the #157 partial-manifest
	// skip machinery kicks in for chunks already uploaded.
	cfg.UploadID = state.UploadID
	cfg.ResumeMode = true
	cfg.ResumeUploadID = state.UploadID

	// #1037: an --encrypt-manifest upload never uses direct mode, which names
	// objects after files; its resume doesn't either.
	if state.EncryptManifest {
		pipeline.RequireChunkedUpload(cfg)
	}

	if kmsClient != nil {
		cfg.KMSClient = kmsClient // a nil *kms.Client in the interface would look configured
	}
	pipeline.ApplyUploadSettings(cfg, state.Settings)
	return cfg
}

func displayUploadInfo(state *resume.UploadState) {
	// Progress percentage
	progress := state.Progress()
	progressBar := makeProgressBar(progress, 40)

	fmt.Printf("   📂 Source:       %s\n", state.SourceDir)
	fmt.Printf("   🪣 Destination:  s3://%s/%s\n", state.Bucket, state.Prefix)
	if state.Region != "" {
		fmt.Printf("   🌍 Region:       %s\n", state.Region)
	}
	fmt.Printf("   📊 Progress:     %s (%.1f%%)\n", progressBar, progress)

	if state.TotalFiles > 0 {
		fmt.Printf("   📄 Files:        %d / %d completed\n",
			state.CompletedFiles, state.TotalFiles)
	}
	if state.TotalBytes > 0 {
		fmt.Printf("   💾 Data:         %s / %s\n",
			humanize.Bytes(uint64(state.CompletedBytes)),
			humanize.Bytes(uint64(state.TotalBytes)))
	}

	fmt.Printf("   ⏰ Started:      %s (%s)\n", // #1254: humanize.Time says "ago"
		state.StartTime.Format("2006-01-02 15:04:05"),
		humanize.Time(state.StartTime))

	fmt.Printf("   💾 Last saved:   %s\n",
		humanize.Time(state.LastSave))

	// Configuration details
	if state.StorageClass != "" {
		fmt.Printf("   📦 Storage:      %s\n", state.StorageClass)
	}
	if state.KMSKeyID != "" {
		fmt.Printf("   🔐 Encryption:   KMS (key: %s)\n", truncateKey(state.KMSKeyID)) // [:20] panicked on a short alias
	}
	if state.ShardCount > 0 {
		fmt.Printf("   🎯 Shards:       %d\n", state.ShardCount)
	}

	// Status
	switch {
	case state.IsComplete():
		fmt.Printf("   ✅ Status:       Complete\n")
	case state.AllFilesStored():
		// #1438: interrupted before its final manifest.
		fmt.Printf("   🔄 Status:       Every file stored; resume writes the final manifest\n")
	default:
		fmt.Printf("   🔄 Status:       In Progress\n")
	}
}

// resumedUploadBytes is the size a completed resume records in the budget:
// the whole upload's, its final manifest's TotalBytes, since the interrupted
// run recorded nothing (#991, #1438). A resumed run's own result counts only
// the chunks it sent. Without a manifest it is fallback.
func resumedUploadBytes(m *manifest.Manifest, fallback int64) int64 {
	if m != nil && m.TotalBytes > 0 {
		return m.TotalBytes
	}
	return fallback
}

// makeProgressBar creates a text-based progress bar
func makeProgressBar(percent float64, width int) string {
	filled := int(percent * float64(width) / 100)
	if filled > width {
		filled = width
	}
	if filled < 0 {
		filled = 0
	}

	bar := "["
	for i := 0; i < width; i++ {
		if i < filled {
			bar += "="
		} else if i == filled {
			bar += ">"
		} else {
			bar += " "
		}
	}
	bar += "]"

	return bar
}

// cleanCompletedStates removes state files for completed uploads
func cleanCompletedStates() (int, error) {
	states, err := resume.ListStates()
	if err != nil {
		return 0, err
	}

	count := 0
	for _, state := range states {
		if state.IsComplete() {
			if err := resume.DeleteState(state.UploadID); err != nil {
				fmt.Printf("⚠️  Warning: Failed to delete state %s: %v\n", state.UploadID, err)
				continue
			}
			count++
		}
	}

	return count, nil
}

// truncateKey shortens a KMS key ID or ARN for display.
func truncateKey(k string) string {
	if len(k) <= 20 {
		return k
	}
	return k[:20] + "..."
}
