package cmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/tui"
)

// NewBrowseCmd creates the 'browse' command for interactive TUI file browsing
// and selective restore (Issue #190, #200, #201).
func NewBrowseCmd() *cobra.Command {
	return newBrowseCmd(tui.RunBrowser)
}

// browseSelector collects the files to restore from m and their destination,
// with destHint as the default: the terminal UI, or a test's stand-in for it.
type browseSelector func(m *manifest.Manifest, destHint string) (*tui.RestoreResult, error)

// newBrowseCmd is NewBrowseCmd with the files chosen by selectFiles.
func newBrowseCmd(selectFiles browseSelector) *cobra.Command {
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
		allowRelocated bool         // #1426
		trustPlaintext bool         // #1581
		trustKeys      manifestKeys // #2300
		allowMixed     bool         // #2302: --allow-mixed-roots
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
                      (above 0; leave it out for no cap)

A plaintext manifest beside data stored under a KMS key must itself be stored
under that key, as CargoShip has stored it since v0.44.0. One stored without it
may have replaced an encrypted manifest (--encrypt-manifest), so browse
restores nothing from it; --trust-plaintext-manifest accepts one you know is
genuine. One written before v0.44.0 gets a warning.

A version whose chain's versions were uploaded from different source
directories, or a compacted chain of them, lists the older directories' files
under their whole path, with a file a newer version replaced among them. A
selection that holds any of them is refused, as download refuses it, before
anything is restored or retrieved; one of files under the version's own root
is restored with a warning. --allow-mixed-roots restores the selection anyway.

Examples:
  # Open the interactive browser
  cargoship browse s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./restored

  # Restore from Glacier with standard tier, wait for completion
  cargoship browse s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 --tier standard --wait
`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			ctx := context.Background()
			s3URL := args[0]

			// OUTPUT_DIR can be provided as arg or supplied interactively in the TUI.
			var outputDirHint string
			if len(args) == 2 {
				outputDirHint = args[1]
			}

			// #1238: an upload's URL, parsed as info parses it; with
			// --dataset-id, the dataset's bucket and prefix.
			bucket, prefix, uploadID, err := parseVersionedTarget(s3URL, datasetID)
			if err != nil {
				return err
			}
			// #998: parse --tier before the TUI and any AWS call.
			restoreTier, err := s3pkg.ParseRestoreTier(tier)
			if err != nil {
				return fmt.Errorf("%w: --tier: %w", ErrUsage, err)
			}
			if err := checkGlacierFlags(cmd, restoreDays, maxRestoreCost); err != nil { // #1651
				return err
			}
			if err := checkCacheGB(cmd, cacheGB); err != nil {
				return err
			}
			asOf, err := parseVersionFlags(datasetID, version, asOfStr) // #1463
			if err != nil {
				return err
			}

			cfg, err := loadAWSConfig(ctx, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}

			s3Client := newS3Client(cfg)
			kmsClient := newKMSClient(cfg, s3Client, bucket)

			// #603: version-aware browse. With --dataset-id the S3_URL is a
			// bucket/prefix; resolve the requested version of the dataset to a
			// concrete upload, then browse its effective view (mirrors restore).
			if datasetID != "" {
				// #1428: as restore, refused when a manifest here can't be
				// read, unless --version names one that can.
				sel, serr := resolveDatasetVersion(ctx, termsafe.Stdout(), s3Client, kmsClient, bucket, prefix, datasetID, version, asOf)
				if serr != nil {
					return serr
				}
				uploadID = sel.UploadID
				termsafe.Printf("🎯 Dataset %s: browsing v%d (upload %s)\n", datasetID, sel.VersionOrdinal, uploadID)
			}

			// Load the manifest and, for an incremental sync, resolve the chain to
			// the full effective dataset (#552/#603) — so the browser lists (and
			// can restore) every current file, not just this version's delta.
			// Shared with `restore` via loadEffectiveManifest.
			m, es, err := loadEffectiveManifest(ctx, s3Client, kmsClient, bucket, prefix, uploadID, allowRelocated)
			if err != nil {
				return err
			}

			// #972: the TUI only collects the selection and the destination
			// (pre-filled from OUTPUT_DIR). The one restore is below, with the
			// bucket override, existing-file policy and Glacier pre-flight.
			result, err := selectFiles(m, outputDirHint)
			if err != nil {
				return fmt.Errorf("browser error: %w", err)
			}

			if result.Cancelled || len(result.SelectedPaths) == 0 {
				termsafe.Println("No files selected.")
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

			// #2661: once the files are chosen, SIGINT and SIGTERM stop the
			// restore, as they stop restore's (#2619): it removes the
			// temporary files of the files it was writing, and exits 130 or
			// 143. The terminal UI took Ctrl-C as its quit key until then.
			ctx, signals := catchReadSignals("restore", "restored")
			defer func() { err = signals.outcome(cmd.ErrOrStderr(), err) }()
			const again = "run the same browse command again"
			signals.finishBy(destDir, againUnder(&existing, again, " and select the files again", "restore the rest"),
				again+" and select the files again")

			// SetBucket: fetch from the bucket this manifest was just read from,
			// not the one recorded inside it. Without it the Glacier pre-flight
			// below checks `bucket` while the download goes somewhere else — the
			// same split that made #334 undetectable. (#335)
			// SetPrefix: likewise the prefix it was read from (#1032).
			// #1581: as restore (#1560), a read of data whose plaintext
			// manifest isn't stored under the data's KMS key fails; #1615: and
			// so does one through a plaintext manifest of its chain.
			storage := es.readGuard(s3Client, kmsClient, bucket, prefix, uploadID, trustPlaintext, trustKeys)
			se := oneCallExtractor(m, storage).SetBucket(bucket).
				SetPrefix(prefix).
				SetExisting(existing.policy()).
				SetNewestNameWins(existing.newestNameWins). // #1433
				SetKeepCopies(existing.keepCopies)          // #1972

			// #2302: as download refuses them (#1713 review), files outside
			// the version's source root, before any retrieval is requested.
			if !allowMixed {
				if err := outsideRootRefusal(se, m, es.mixedRoots, uploadID, result.SelectedPaths, "restore", "the files selected", true,
					func(root string) string {
						return "re-run with --allow-mixed-roots to restore them anyway, or select only files under " + root
					}); err != nil {
					return err
				}
			}

			// #2017 review round 2: as restore decides them, the copies are
			// decided before a Glacier retrieval is requested.
			copies, err := planCopies(se, result.SelectedPaths)
			if err != nil {
				return err
			}
			if copies.refusal != nil {
				return copies.refusal
			}

			// Glacier pre-flight check on the chunks needed for selected files,
			// but for those only files the destination can't create need
			// (#2104). #973: the cost cap is applied before any retrieval is
			// requested.
			gr := chunkRestorer(s3Client, restoreDays, se, storage)
			plan, err := glacierPreflight(ctx, termsafe.Stdout(), gr, bucket, restoreRun{se: se, targets: result.SelectedPaths,
				destDir: destDir, wait: wait}, restoreTier, maxRestoreCost)
			if err != nil {
				return err
			}
			report, chunkKeys := plan.report, plan.keys
			if err := requestGlacierRestores(ctx, gr, bucket, report, restoreTier); err != nil {
				return err
			}

			if summary := s3pkg.FormatAccessibilityReport(report, restoreTier); summary != "" {
				termsafe.Print(summary)
			}

			if !report.AllAccessible() {
				if wait {
					pending := append(report.InProgress, report.JustRequested...)
					termsafe.Printf("⏳ Waiting for %d chunk(s) to be restored from Glacier…\n", len(pending))
					if err := gr.WaitForRestore(ctx, bucket, pending, s3pkg.DefaultGlacierPollInterval, func(n int) {
						termsafe.Printf("   Still waiting for %d chunk(s)…\n", n)
					}); err != nil {
						return fmt.Errorf("waiting for Glacier restore: %w", err)
					}
					termsafe.Println("✅ All chunks are accessible.")
				} else {
					termsafe.Printf("\n⏳ %d chunk(s) are not yet accessible; nothing was restored.\n", len(report.Frozen)+len(report.InProgress))
					termsafe.Println("   Re-run with --wait to block until restoration completes.")
					// #979: exit 75, not 0: the retrieval is requested, nothing
					// is restored yet.
					return fmt.Errorf("%w%w", ErrSilent, ErrPending)
				}
			}

			termsafe.Printf("🚀 Restoring %d file(s) to %s…\n", len(result.SelectedPaths), destDir)
			// #2512: as restore, it reads none of the files the pre-flight
			// kept, whose chunks it may not have checked.
			stats, err := se.SetKeptTargets(plan.kept).BatchRestore(ctx, result.SelectedPaths, destDir)
			signals.read(stats)
			if err != nil {
				return fmt.Errorf("restore failed: %w", err)
			}
			printCopies(cmd.ErrOrStderr(), stats)
			if err := readRefusal(termsafe.Stdout(), storage, "restore", stats.Restored, destDir); err != nil {
				return err
			}

			// Same exit-code contract as `restore` (#336): BatchRestore counts
			// per-file failures and continues, so err == nil on total failure.
			termsafe.Println(restoreBanner(stats))
			termsafe.Printf("   Files restored:    %d\n", stats.Restored)
			if stats.Skipped > 0 {
				termsafe.Printf("   Kept (existing):   %d\n", stats.Skipped)
			}
			printSuperseded(stats)
			if stats.Failed > 0 {
				termsafe.Printf("   Files failed:      %d\n", stats.Failed)
			}
			termsafe.Print(downloadedLine(m, stats.ChunksDownloaded)) // #1310
			termsafe.Print(retrievalCostLines(report, ""))
			// #1391: the egress of what was downloaded, if it left AWS.
			if stats.ChunksDownloaded > 0 {
				region := cargoconfig.ClientBucketRegion(s3Client, bucket)
				termsafe.Print(egressLines(estimateRestoreEgress(ctx, cfg, region, se.StoredBytes(chunkKeys)), region))
			}
			termsafe.Printf("   Output directory:  %s\n", destDir)
			return keptGoneRetry(restoreOutcomeError(stats), stats, "run browse again, and select them,")
		},
	}

	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().Int64Var(&cacheGB, "cache-gb", 10, cacheGBUsage)
	deprecateCacheGB(cmd)
	existing.add(cmd)
	cmd.Flags().StringVar(&tier, "tier", "", "Glacier retrieval tier: expedited (not for DEEP_ARCHIVE), standard (default), bulk")
	cmd.Flags().BoolVar(&wait, "wait", false, "Block until Glacier restoration completes before downloading")
	cmd.Flags().Float64Var(&maxRestoreCost, "max-restore-cost", 0, maxRestoreCostUsage)
	cmd.Flags().Int32Var(&restoreDays, "restore-days", 7, restoreDaysUsage)
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "Browse a version of this dataset (S3_URL is then the bucket/prefix); see 'cargoship dataset list'")
	cmd.Flags().IntVar(&version, "version", 0, "With --dataset-id: the version ordinal to browse (default: latest)")
	cmd.Flags().StringVar(&asOfStr, "as-of", "", "With --dataset-id: browse the newest version made on or before this day (YYYY-MM-DD, in the local time zone)")
	addAllowRelocatedFlag(cmd, &allowRelocated)
	addTrustPlaintextManifestFlag(cmd, &trustPlaintext)
	addTrustManifestKeyFlag(cmd, &trustKeys)
	addAllowMixedRootsFlag(cmd, &allowMixed, "Restore")

	return cmd
}

// outsideRootRefusal is the refusal to verb (restore, or the shell's read)
// targets, files of m, the dataset of upload uploadID, when some of them
// aren't under the source root m's version records, without
// --allow-mixed-roots (#2302). As download refuses them (#1713 review), it
// goes by the files asked for (what), not by whether the chain records two
// roots: such a file may be a copy a newer version replaced, and, when writes
// is set, is written under its whole path. hint, given that root, says how to
// go ahead. A target se doesn't resolve is the restore's to report.
func outsideRootRefusal(se *manifest.SelectiveExtractor, m *manifest.Manifest, mr mixedRoots, uploadID string,
	targets []string, verb, what string, writes bool, hint func(root string) string) error {
	files := make([]manifest.FileEntry, 0, len(targets))
	for _, target := range targets {
		if e, err := se.ResolveFile(target); err == nil && e != nil {
			files = append(files, *e)
		}
	}
	sel := manifest.SelectionOutsideRoot(m, files)
	if sel.Files == 0 {
		return nil
	}
	return mr.outsideRefusalOf(verb, uploadID, what, sel, writes, hint(sel.SourcePath))
}
