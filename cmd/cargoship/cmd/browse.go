package cmd

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/tui"
)

// NewBrowseCmd creates the 'browse' command for interactive TUI file browsing
// and selective restore (Issue #190, #200, #201).
func NewBrowseCmd() *cobra.Command {
	var existing existingFileFlags // #915
	var (
		region         string
		cacheGB        int64
		tier           string
		wait           bool
		maxRestoreCost float64
		restoreDays    int32
		datasetID      string // #603: version-aware browse
		version        int
		asOfStr        string
	)

	cmd := &cobra.Command{
		Use:   "browse S3_URL [OUTPUT_DIR]",
		Short: "Interactively browse and restore files from a CargoShip archive",
		Long: `Open an interactive terminal UI to browse manifest contents and select files for restore.

Navigation:
  ↑/↓          Navigate file list
  space        Toggle selection on highlighted file
  enter        Confirm restore of selected files
  /            Enter incremental search mode
  d            Cycle DVC stage filter
  g            Cycle git commit filter
  a            Select all visible files
  c            Clear selection
  q / ctrl+c   Quit without restoring

Glacier/Deep Archive:
  --tier       Retrieval tier if files are archived: expedited, standard (default), bulk
  --wait       Block until Glacier restoration completes before downloading
  --max-restore-cost  Abort restore if estimated retrieval cost exceeds this USD limit

Examples:
  # Open the interactive browser
  cargoship browse s3://my-bucket/uploads/20240101-abc123 ./restored

  # Use a larger cache for big datasets
  cargoship browse s3://my-bucket/uploads/20240101-abc123 ./restored --cache-gb 20

  # Restore from Glacier with standard tier, wait for completion
  cargoship browse s3://my-bucket/uploads/20240101-abc123 --tier standard --wait
`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			s3URL := args[0]

			// OUTPUT_DIR can be provided as arg or supplied interactively in the TUI.
			var outputDirHint string
			if len(args) == 2 {
				outputDirHint = args[1]
			}

			bucket, prefix, err := parseS3URL(s3URL)
			if err != nil {
				return fmt.Errorf("invalid S3 URL: %w", err)
			}

			cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}

			s3Client := s3.NewFromConfig(cfg)
			kmsClient := kms.NewFromConfig(cfg)

			// #603: version-aware browse. With --dataset-id the S3_URL is a
			// bucket/prefix; resolve the requested version of the dataset to a
			// concrete upload, then browse its effective view (mirrors restore).
			var actualPrefix, uploadID string
			switch {
			case datasetID != "":
				if version > 0 && asOfStr != "" {
					return fmt.Errorf("--version and --as-of are mutually exclusive")
				}
				var asOf time.Time
				if asOfStr != "" {
					d, perr := time.Parse("2006-01-02", asOfStr)
					if perr != nil {
						return fmt.Errorf("invalid --as-of %q (use YYYY-MM-DD): %w", asOfStr, perr)
					}
					asOf = d.Add(24*time.Hour - time.Nanosecond)
				}
				all, lerr := listUploadManifests(ctx, s3Client, kmsClient, bucket, prefix)
				if lerr != nil {
					return lerr
				}
				sel, serr := selectDatasetVersion(ctx, all, inMemoryFetch(all), datasetID, version, asOf)
				if serr != nil {
					return serr
				}
				actualPrefix, uploadID = prefix, sel.UploadID
				fmt.Printf("🎯 Dataset %s: browsing v%d (upload %s)\n", datasetID, sel.VersionOrdinal, uploadID)
			default:
				if version > 0 || asOfStr != "" {
					return fmt.Errorf("--version/--as-of require --dataset-id")
				}
				if idx := strings.Index(prefix, "/uploads/"); idx != -1 {
					actualPrefix = prefix[:idx]
					uploadID = prefix[idx+9:]
				} else {
					uploadID = prefix
				}
			}

			// Load the manifest and, for an incremental sync, resolve the chain to
			// the full effective dataset (#552/#603) — so the browser lists (and
			// can restore) every current file, not just this version's delta.
			// Shared with `restore` via loadEffectiveManifest.
			m, err := loadEffectiveManifest(ctx, s3Client, kmsClient, bucket, actualPrefix, uploadID)
			if err != nil {
				return err
			}

			// #972: the TUI only collects the selection and the destination
			// (pre-filled from OUTPUT_DIR). The one restore is below, with the
			// bucket override, existing-file policy and Glacier pre-flight.
			result, err := tui.RunBrowser(m, outputDirHint)
			if err != nil {
				return fmt.Errorf("browser error: %w", err)
			}

			if result.Cancelled || len(result.SelectedPaths) == 0 {
				fmt.Println("No files selected.")
				return nil
			}

			destDir := result.DestDir
			if destDir == "" {
				if outputDirHint != "" {
					destDir = outputDirHint
				} else {
					return fmt.Errorf("no output directory specified")
				}
			}

			maxCacheBytes := cacheGB * 1024 * 1024 * 1024
			// SetBucket: fetch from the bucket this manifest was just read from,
			// not the one recorded inside it. Without it the Glacier pre-flight
			// below checks `bucket` while the download goes somewhere else — the
			// same split that made #334 undetectable. (#335)
			// SetPrefix: likewise the prefix it was read from (#1032).
			se := manifest.NewSelectiveExtractor(m, s3Client, maxCacheBytes).SetBucket(bucket).
				SetPrefix(actualPrefix).
				SetExisting(existing.policy())

			// Glacier pre-flight check on the chunks needed for selected files.
			restoreTier := s3pkg.RestoreTier(tier)
			if restoreTier == "" {
				restoreTier = s3pkg.DefaultRestoreTier
			}
			chunkKeys := se.ChunkKeysForPaths(result.SelectedPaths)

			// #973: the cost cap is applied before any retrieval is requested.
			gr := s3pkg.NewGlacierRestorer(s3Client, restoreDays)
			report, err := glacierPreflight(ctx, gr, bucket, chunkKeys, restoreTier, maxRestoreCost)
			if err != nil {
				return err
			}
			if err := requestGlacierRestores(ctx, gr, bucket, report, restoreTier); err != nil {
				return err
			}

			if summary := s3pkg.FormatAccessibilityReport(report, restoreTier); summary != "" {
				fmt.Print(summary)
			}

			if !report.AllAccessible() {
				if wait {
					pending := append(report.InProgress, report.JustRequested...)
					fmt.Printf("⏳ Waiting for %d chunk(s) to be restored from Glacier…\n", len(pending))
					if err := gr.WaitForRestore(ctx, bucket, pending, s3pkg.DefaultGlacierPollInterval, func(n int) {
						fmt.Printf("   Still waiting for %d chunk(s)…\n", n)
					}); err != nil {
						return fmt.Errorf("waiting for Glacier restore: %w", err)
					}
					fmt.Println("✅ All chunks are accessible.")
				} else {
					fmt.Printf("\n⏳ %d chunk(s) are not yet accessible; nothing was restored.\n", len(report.Frozen)+len(report.InProgress))
					fmt.Println("   Re-run with --wait to block until restoration completes.")
					// #979: exit 75, not 0: the retrieval is requested, nothing
					// is restored yet.
					return fmt.Errorf("%w%w", ErrSilent, ErrPending)
				}
			}

			fmt.Printf("🚀 Restoring %d file(s) to %s…\n", len(result.SelectedPaths), destDir)
			stats, err := se.BatchRestore(ctx, result.SelectedPaths, destDir)
			if err != nil {
				return fmt.Errorf("restore failed: %w", err)
			}

			// Same exit-code contract as `restore` (#336): BatchRestore counts
			// per-file failures and continues, so err == nil on total failure.
			if stats.Restored > 0 {
				fmt.Printf("✅ Restore complete!\n")
			} else {
				fmt.Printf("❌ Restore failed: no files were restored\n")
			}
			fmt.Printf("   Files restored:    %d\n", stats.Restored)
			if stats.Skipped > 0 {
				fmt.Printf("   Kept (existing):   %d\n", stats.Skipped)
			}
			if stats.Failed > 0 {
				fmt.Printf("   Files failed:      %d\n", stats.Failed)
			}
			fmt.Printf("   Chunks downloaded: %d\n", stats.ChunksDownloaded)
			if report.EstimatedCostUSD > 0 {
				fmt.Printf("   Retrieval cost:    $%.4f USD\n", report.EstimatedCostUSD)
			}
			fmt.Printf("   Output directory:  %s\n", destDir)
			return restoreOutcomeError(stats)
		},
	}

	cmd.Flags().StringVarP(&region, "region", "r", "us-east-1", "AWS region")
	cmd.Flags().Int64Var(&cacheGB, "cache-gb", 10, "LRU chunk cache size in GB")
	existing.add(cmd)
	cmd.Flags().StringVar(&tier, "tier", "", "Glacier retrieval tier: expedited, standard (default), bulk")
	cmd.Flags().BoolVar(&wait, "wait", false, "Block until Glacier restoration completes before downloading")
	cmd.Flags().Float64Var(&maxRestoreCost, "max-restore-cost", 0, "Abort if estimated retrieval cost exceeds this USD amount")
	cmd.Flags().Int32Var(&restoreDays, "restore-days", 7, "Days to keep Glacier restored copy available")
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "Browse a version of this dataset (S3_URL is then the bucket/prefix); see 'cargoship dataset list'")
	cmd.Flags().IntVar(&version, "version", 0, "With --dataset-id: the version ordinal to browse (default: latest)")
	cmd.Flags().StringVar(&asOfStr, "as-of", "", "With --dataset-id: browse the newest version at or before this date (YYYY-MM-DD)")

	return cmd
}
