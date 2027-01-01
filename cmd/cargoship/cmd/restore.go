package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// NewRestoreCmd creates the 'restore' command for hash-based and DVC-aware
// selective file restoration (Issue #189, #200, #201).
func NewRestoreCmd() *cobra.Command {
	var (
		hash           string
		filePaths      []string
		gitCommit      string
		dvcStage       string
		region         string
		cacheGB        int64
		jsonOutput     bool
		tier           string
		wait           bool
		dryRun         bool
		maxRestoreCost float64
		restoreDays    int32
		noVerify       bool
		flatten        bool
		existing       existingFileFlags // #915
		all            bool              // #617: restore every file in the manifest (disaster recovery)
		datasetID      string            // #521: version-aware restore
		version        int
		asOfStr        string
		allowRelocated bool         // #1426
		trustPlaintext bool         // #1560
		trustKeys      manifestKeys // #2300
		allowMixed     bool         // #1713: --allow-mixed-roots
	)

	cmd := &cobra.Command{
		Use:   "restore S3_URL OUTPUT_DIR",
		Short: "Restore specific files from a CargoShip archive using hash, path, commit, or DVC stage",
		Long: `Restore targeted files from a CargoShip archive without downloading the whole dataset.

Restoration modes (pick exactly one; --file can repeat):
  --hash        : Restore a single file by its MD5 content hash
  --file        : Restore one or more files by path: the recorded path, a
                  unique path suffix, or a unique file name
  --git-commit  : Restore all files from a specific git commit
  --dvc-stage   : Restore all files produced by a DVC pipeline stage
  --all         : Restore every file in the upload (disaster recovery)

A mode given empty (--file "", --hash "", --git-commit "" or --dvc-stage "")
is a usage error, and nothing is restored or created.

Glacier/Deep Archive support:
  --tier        : Retrieval tier. GLACIER: expedited (1-5 min), standard (3-5 h),
                  bulk (5-12 h). Deep Archive: standard (within 12 h), bulk
                  (within 48 h); it has no expedited tier.
  --wait        : Block until Glacier restoration completes before downloading
  --dry-run     : Show what would be restored (size, cost) without downloading

  Without --wait, a restore whose chunks are still archived requests their
  retrieval, saves a restore job, and exits 75 with nothing restored yet;
  finish it with 'cargoship restore jobs download JOB_ID'.

Budget controls:
  --max-restore-cost : Abort if estimated retrieval cost exceeds this USD limit
                       (above 0; leave it out for no cap)

A plaintext manifest beside data stored under a KMS key must itself be stored
under that key, as CargoShip has stored it since v0.44.0. One stored without it
may have replaced an encrypted manifest (--encrypt-manifest), so restore
refuses it and writes nothing from it; --trust-plaintext-manifest accepts one
you know is genuine. One written before v0.44.0 gets a warning.

An incremental version whose chain's versions record different source
directories (an upload --incremental --prev-manifest of a parent uploaded from
another directory) is refused: files are matched by their whole path, so a
file a newer version replaced would come back, and an older directory's files
would be written under their whole path. --allow-mixed-roots restores it
anyway. Then a newer version whose source ignores case hides an older
version's file at the same path without case, even one whose own root keeps
case, as /data/dir, uploaded from macOS, hides /Data/dir/x, uploaded from
Linux (#2796): the restore leaves it out without a word, and restore
--version of the older version still finds it. Restore, list and verify name
each directory and its versions. So is
a version a prune compacted from such a chain, whose files aren't all under
the source root its manifest records; restore, list and verify name that root
and a file outside it.

Examples:
  # Restore a file by its MD5 hash
  cargoship restore s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./out \
    --hash d8e8fca2dc0f896fd7cb4cb0031ba249

  # Restore specific files by path
  cargoship restore s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./out \
    --file data/train.csv --file models/model.pkl

  # Restore all files from a DVC pipeline stage
  cargoship restore s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./out \
    --dvc-stage preprocess

  # Restore an ENTIRE upload — disaster recovery. Needs only read access + the
  # decryption key, not the box (or writer id) that produced it.
  cargoship restore s3://my-bucket/prefix/writers/lab-nas-1/uploads/20261201-a1b2c3d4e5f60718 ./out --all

  # Restore from Glacier with standard retrieval tier, wait for completion
  cargoship restore s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./out \
    --dvc-stage train --tier standard --wait

  # Dry-run: show estimated cost without restoring
  cargoship restore s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./out \
    --dvc-stage train --dry-run
`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			// #2619: SIGINT and SIGTERM stop the restore, which removes the
			// temporary files of the files it was writing, and exit 130 or 143.
			ctx, signals := catchReadSignals("restore", "restored")
			defer func() { err = signals.outcome(cmd.ErrOrStderr(), err) }()
			s3URL := args[0]
			outputDir := args[1]
			signals.at(outputDir, &existing)

			// #1238: an upload's URL, parsed as info parses it; with
			// --dataset-id, the dataset's bucket and prefix.
			bucket, prefix, uploadID, err := parseVersionedTarget(s3URL, datasetID)
			if err != nil {
				return err
			}
			// #998: parse --tier before any AWS call; a typo was sent as Standard.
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
			if err := checkEmptyRestoreModes(cmd, filePaths); err != nil { // #3027
				return err
			}

			// --all restores the whole upload; it is standalone (validated before any
			// AWS call so a bad flag combo fails fast, not after a manifest download).
			if all && (hash != "" || len(filePaths) > 0 || gitCommit != "" || dvcStage != "") {
				return fmt.Errorf("%w: --all cannot be combined with --hash/--file/--git-commit/--dvc-stage", ErrUsage) // #1309
			}
			// #1254: the modes are a switch, so a second one was ignored without
			// a word. Refuse the combination, as for --all, and no mode at all,
			// both before any AWS call.
			if err := oneRestoreMode(all, hash, filePaths, gitCommit, dvcStage); err != nil {
				return err
			}
			asOf, err := parseVersionFlags(datasetID, version, asOfStr)
			if err != nil {
				return err
			}
			// #894: with --json, stdout is the JSON result alone; progress
			// lines go to stderr.
			progress := termsafe.Stdout()
			if jsonOutput {
				progress = termsafe.Stderr()
			}

			cfg, err := loadAWSConfig(ctx, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}

			s3Client := newS3Client(cfg)
			kmsClient := newKMSClient(cfg, s3Client, bucket)

			// #521: version-aware restore. With --dataset-id the S3_URL is a
			// bucket/prefix (not a specific /uploads/<id>); resolve the requested
			// version of the dataset to a concrete upload, then restore it via the
			// existing path (chain-follow below still assembles the full dataset).
			if datasetID != "" {
				// #1428: refused when a manifest here can't be read, unless
				// --version names one that can.
				sel, serr := resolveDatasetVersion(ctx, progress, s3Client, kmsClient, bucket, prefix, datasetID, version, asOf)
				if serr != nil {
					return serr
				}
				uploadID = sel.UploadID
				_, _ = fmt.Fprintf(progress, "🎯 Dataset %s: restoring v%d (upload %s)\n", datasetID, sel.VersionOrdinal, uploadID)
			}

			// Load the manifest and, for an incremental sync, resolve the chain to
			// the full effective dataset (#552). Shared with `browse` so the two
			// can't diverge on chain handling.
			m, es, err := loadEffectiveManifestTo(ctx, progress, s3Client, kmsClient, bucket, prefix, uploadID, allowRelocated)
			if err != nil {
				return err
			}
			// #1713: a chain whose versions record different source roots
			// restores files a newer version replaced, and the older roots'
			// files under their whole path. Not without being asked.
			if es.mixedRoots.any() && !allowMixed {
				return es.mixedRoots.refusal("restore", uploadID, "re-run with --allow-mixed-roots to restore it anyway")
			}

			// SetBucket/SetPrefix: fetch from where the manifest was just read,
			// not the stale location recorded inside it, so a copied or
			// replicated archive restores from where it actually is (#335, #1032).
			// #1560: a read of data whose plaintext manifest isn't stored
			// under the data's KMS key fails, so nothing is written from it;
			// #1615: and so does one through a plaintext manifest of its chain.
			storage := es.readGuard(s3Client, kmsClient, bucket, prefix, uploadID, trustPlaintext, trustKeys)
			se := oneCallExtractor(m, storage).
				SetBucket(bucket).
				SetPrefix(prefix).
				SetVerify(!noVerify).
				SetFlatten(flatten).
				SetExisting(existing.policy()).
				SetNewestNameWins(existing.newestNameWins). // #1433
				SetKeepCopies(existing.keepCopies)          // #1972

			// Resolve target paths; their chunk keys are resolved below.
			var targetPaths []string

			switch {
			case all:
				// #2714 review round 3: a split file's parts are entries of
				// one path, which allFilePaths gives once a part, so --all
				// names each file once too, as every other selection does.
				targetPaths = se.DistinctTargets(allFilePaths(m))
				if len(targetPaths) == 0 {
					return fmt.Errorf("manifest records no files to restore")
				}
				// Treat --all as "every recorded path" downstream (Glacier job-save
				// and the actual BatchRestore both read filePaths).
				filePaths = targetPaths

			case hash != "":
				// Resolve hash to path so we can get chunk keys.
				q := manifest.NewManifestQuery(m)
				entry, ok := q.FindFileByHash(hash)
				if !ok {
					return fmt.Errorf("no file with content hash %q in manifest", hash)
				}
				targetPaths = []string{entry.Path}

			case dvcStage != "":
				// #3163 (the #3175 review): the stage's files, not their
				// chunk keys. A file the manifest records no object for has
				// none, and BatchRestore fails it, named.
				targetPaths = se.DistinctTargets(se.DVCStagePaths(dvcStage))
				if len(targetPaths) == 0 {
					return fmt.Errorf("no files found for DVC stage %q", dvcStage)
				}

			case gitCommit != "":
				targetPaths = se.DistinctTargets(se.CommitPaths(gitCommit))
				if len(targetPaths) == 0 { // its files, as for a DVC stage
					return fmt.Errorf("no files found for git commit %q", gitCommit)
				}

			case len(filePaths) > 0:
				// The #2714 review, round 2: a file named twice is named
				// once, as BatchRestore restores it once (#2702), so the
				// pre-flight, the dry run and a saved job see the files the
				// restore restores. A dry run listed one it would fail
				// once a name.
				filePaths = se.DistinctTargets(filePaths)
				targetPaths = filePaths

			default: // oneRestoreMode refused this before any AWS call
				return errNoRestoreMode
			}

			// #2017 review round 2: the copies of a file that one version
			// records under two spellings of its root (#1972) are decided
			// before a Glacier retrieval, which is paid, is requested or a
			// job saved. A bad --keep-copy is a usage error, and a restore
			// that will be refused is refused now, not when the job is
			// downloaded; a dry run says what the restore will do.
			copies, err := planCopies(se, targetPaths)
			if err != nil {
				return err
			}
			if copies.refusal != nil && !dryRun {
				return copies.refusal
			}
			// Glacier pre-flight check when a tier is requested or as a safety check.
			// #973: check and cost-cap first, request retrieval only after the
			// dry-run return below. #2104: its chunks leave out those only
			// files the destination can't create need (#2072).
			gr := chunkRestorer(s3Client, restoreDays, se, storage)
			plan, err := glacierPreflight(ctx, progress, gr, bucket, restoreRun{se: se, targets: targetPaths,
				destDir: outputDir, dryRun: dryRun, wait: wait}, restoreTier, maxRestoreCost)
			if err != nil {
				return err
			}
			report, chunkKeys := plan.report, plan.keys
			if !dryRun {
				if err := requestGlacierRestores(ctx, gr, bucket, report, restoreTier); err != nil {
					return err
				}
			}

			// Print Glacier status.
			if summary := s3pkg.FormatAccessibilityReport(report, restoreTier); summary != "" {
				_, _ = fmt.Fprint(progress, summary)
			}

			if dryRun {
				// #1886 review round 3: a dry run says which file it took a
				// `\` target for, as the restore says (printSlashed).
				if !all {
					printSlashed(cmd.ErrOrStderr(), "Would restore", se.SlashedTargets(filePaths, outputDir))
				}
				copies.print(cmd.ErrOrStderr())
				refusal := planRefusal(se, copies, targetPaths, outputDir, !report.AllAccessible())
				refusal.print(cmd.ErrOrStderr())
				// #2617: the refusal of the reads the restore would make, with
				// which it exits 1, as the restore does: of the objects the
				// pre-flight HEADed, which are those it reads (the #2634
				// review). One that reads nothing refuses none.
				var readRefused error
				if len(chunkKeys) > 0 || len(report.Refused) > 0 {
					readRefused = dryRunReadRefusal(ctx, progress, storage, "restore", report.Objects, report.Refused)
				}
				// #1119: chunkKeys are resolved keys; StoredBytes resolves the
				// manifest's own keys to match, and counts direct objects too.
				totalBytes := se.StoredBytes(chunkKeys)
				// #1391: what downloading them out of AWS would cost.
				egress := estimateRestoreEgress(ctx, cfg, cargoconfig.ClientBucketRegion(s3Client, bucket), totalBytes)
				if jsonOutput {
					// #894: a --json dry run reports as JSON too.
					out := map[string]any{
						"dry_run": true, "chunks": len(chunkKeys), "bytes": totalBytes,
						"retrieval_cost_usd": report.EstimatedCostUSD, "tier": string(restoreTier),
						"retrieval_cost_list_net": report.RetrievalListNet,
						"egress_cost_usd":         egressCostUSD(egress),
					}
					if egress != nil {
						out["egress"] = egress
					}
					if len(report.DiscountsApplied) > 0 {
						out["discounts_applied"] = report.DiscountsApplied
					}
					if free := retrievalNoFeeJSON(report); free != nil {
						out["retrieval_no_fee"] = free // #1535
					}
					copies.addTo(out)
					refusal.addTo(out) // #2146
					plan.addTo(out)    // #2108 review, Low 3
					if readRefused != nil {
						out["read_refused"] = readRefused.Error() // #2617
					}
					if err := json.NewEncoder(termsafe.Stdout()).Encode(out); err != nil {
						return err
					}
					return dryRunExit(readRefused)
				}
				termsafe.Printf("\n📊 Dry-run summary:\n")
				if m.IsDirectUpload() {
					// #1310: the keys are the files' own objects, stored as they are.
					termsafe.Printf("   Objects:           %d\n", len(chunkKeys))
					termsafe.Printf("   Data (stored):     %s\n", humanize.Bytes(uint64(totalBytes)))
				} else {
					termsafe.Printf("   Chunks:            %d\n", len(chunkKeys))
					termsafe.Printf("   Data (compressed): %s\n", humanize.Bytes(uint64(totalBytes)))
				}
				termsafe.Print(retrievalCostLines(report, fmt.Sprintf(" (%s tier)", restoreTier)))
				termsafe.Print(egressLines(egress, cargoconfig.ClientBucketRegion(s3Client, bucket)))
				termsafe.Print(dryRunUnchecked)
				return dryRunExit(readRefused)
			}

			// If objects are not yet accessible, either wait or advise the user.
			if !report.AllAccessible() {
				if wait {
					pending := append(report.InProgress, report.JustRequested...)
					_, _ = fmt.Fprintf(progress, "⏳ Waiting for %d chunk(s) to be restored from Glacier…\n", len(pending))
					if err := gr.WaitForRestore(ctx, bucket, pending, s3pkg.DefaultGlacierPollInterval, func(n int) {
						_, _ = fmt.Fprintf(progress, "   Still waiting for %d chunk(s)…\n", n)
					}); err != nil {
						return fmt.Errorf("waiting for Glacier restore: %w", err)
					}
					_, _ = fmt.Fprintln(progress, "✅ All chunks are accessible.")
				} else {
					// Save a job so the user can check and download later.
					var jobID string
					jobStore, storeErr := restore.NewDefaultStore()
					if storeErr == nil {
						sel := restore.SelectionCriteria{
							Hash:      hash,
							FilePaths: filePaths,
							GitCommit: gitCommit,
							DVCStage:  dvcStage,
						}
						// The keys where the pre-flight found the chunks, so
						// `restore jobs check` looks there too (#1105).
						// #3006: filled in before its one save. A second save
						// that failed left a job that would download the
						// version the S3 URL names, under none of these.
						job, jobErr := jobStore.NewJob(s3URL, outputDir, cargoconfig.ClientBucketRegion(s3Client, bucket),
							string(restoreTier), restoreDays, bucket, report.Keys(), sel,
							report.EstimatedCostUSD, func(job *restore.Job) {
								// #917: the download repeats THIS restore: the resolved
								// upload (a --dataset-id version) and its options.
								job.Prefix, job.UploadID = prefix, uploadID
								job.Flatten, job.NoVerify = flatten, noVerify
								job.NewestNameWins = existing.newestNameWins // #1433
								job.KeepCopies = existing.keepCopies         // #1972
								job.AllowRelocated = allowRelocated          // #1619
								job.AllowMixedRoots = allowMixed             // #1713 review
								job.TrustPlaintext = trustPlaintext          // #2214
								job.TrustManifestKeys = trustKeys            // #2300
								job.RefusedChunkKeys = report.RefusedKeys()  // #2148
								job.ReadClasses = report.Classes()           // #2465 review, N3
								job.MaxRestoreCost = maxRestoreCost          // round 2's N1: 0 is no cap
								// #2128: the policy the pre-flight passed this restore under.
								job.Overwrite, job.SkipExisting = existing.overwrite, existing.skip
							})
						if jobErr == nil {
							jobID = job.ID
							if !jsonOutput {
								termsafe.Printf("\n💾 Restore job saved: %s\n", job.ID)
								termsafe.Printf("   Check status:  cargoship restore jobs check %s\n", shellArg(job.ID))
								termsafe.Printf("   Download when ready: cargoship restore jobs download %s\n", shellArg(job.ID))
							}
						} else {
							storeErr = jobErr
						}
					}
					// #979: this used to return nil, so a script saw exit 0 with
					// nothing restored.
					return restorePendingOutcome(jsonOutput, pendingStatus{
						JobID:            jobID,
						ChunksPending:    len(report.Frozen) + len(report.InProgress),
						ChunksRequested:  len(report.JustRequested),
						ChunksRefused:    len(report.Refused),
						Tier:             string(restoreTier),
						RetrievalCostUSD: report.EstimatedCostUSD,
					}, storeErr)
				}
			}

			// Perform the actual restore. #2512: of the files the pre-flight
			// kept, whose chunks it may not have checked, it reads none.
			se.SetKeptTargets(plan.kept)
			var stats *manifest.RestoreStats

			switch {
			case hash != "":
				_, _ = fmt.Fprintf(progress, "🔍 Restoring file by hash: %s\n", hash)
				stats, err = se.ExtractFileByHash(ctx, hash, outputDir)

			case dvcStage != "":
				_, _ = fmt.Fprintf(progress, "🔍 Restoring DVC stage: %s\n", dvcStage)
				stats, err = se.BatchRestoreByDVCStage(ctx, dvcStage, outputDir)

			case gitCommit != "":
				_, _ = fmt.Fprintf(progress, "🔍 Restoring git commit: %s\n", gitCommit)
				stats, err = se.BatchRestoreByCommit(ctx, gitCommit, outputDir)

			default:
				_, _ = fmt.Fprintf(progress, "🔍 Restoring %d file(s) by path\n", len(filePaths))
				stats, err = se.BatchRestore(ctx, filePaths, outputDir)
			}
			signals.read(stats)

			if err != nil {
				return fmt.Errorf("restore failed: %w", err)
			}
			// #1560: say why once, rather than once per chunk it failed.
			for _, n := range storage.Notes() {
				_, _ = fmt.Fprintf(progress, "⚠️  %s\n", n)
			}
			printSlashed(cmd.ErrOrStderr(), "Restored", stats.Slashed)
			printCopies(cmd.ErrOrStderr(), stats)
			if serr := storage.Err(); serr != nil {
				written := ""
				if stats.Restored > 0 {
					written = fmt.Sprintf(" (%d file(s) whose reads weren't refused were restored to %s)", stats.Restored, outputDir)
				}
				return fmt.Errorf("restore refused: %w%s; %s", serr, written, manifestTrustHint(serr))
			}

			// #336: BatchRestore is deliberately partially tolerant — it counts a
			// failure and carries on rather than aborting, so err == nil even
			// when nothing was restored. Reporting that as success is the worst
			// failure mode this tool has: restore is overwhelmingly scripted
			// (`cargoship restore ... && rm -rf ./local`), so a green exit code
			// on an empty restore is what deletes someone's only copy. The exit
			// code has to agree with the numbers printed beside it.
			// #1391: the egress of what was downloaded, if it left AWS.
			var egress *cost.EgressEstimate
			if stats.ChunksDownloaded > 0 {
				egress = estimateRestoreEgress(ctx, cfg, cargoconfig.ClientBucketRegion(s3Client, bucket), se.StoredBytes(chunkKeys))
			}
			if jsonOutput {
				errs := stats.Errors
				if errs == nil {
					errs = []string{}
				}
				errJSON, _ := json.Marshal(errs)
				termsafe.Printf(`{"restored":%d,"failed":%d,"skipped":%d,"superseded":%d,"copies_left_out":%d,"bytes":%d,"chunks_downloaded":%d,"retrieval_cost_usd":%.4f,"egress_cost_usd":%.4f,"errors":%s}`+"\n",
					stats.Restored, stats.Failed, stats.Skipped, stats.Superseded, stats.CopiesLeftOut, stats.Bytes, stats.ChunksDownloaded, report.EstimatedCostUSD, egressCostUSD(egress), errJSON)
				return keptGoneRetry(restoreOutcomeError(stats), stats, "run the restore again")
			}

			termsafe.Println(restoreBanner(stats))
			termsafe.Printf("   Files restored:    %d\n", stats.Restored)
			if stats.Skipped > 0 {
				termsafe.Printf("   Kept (existing):   %d\n", stats.Skipped)
			}
			printSuperseded(stats)
			if stats.Failed > 0 {
				termsafe.Printf("   Files failed:      %d\n", stats.Failed)
			}
			termsafe.Printf("   Data written:      %s\n", humanize.Bytes(uint64(stats.Bytes)))
			termsafe.Print(downloadedLine(m, stats.ChunksDownloaded)) // #1310
			termsafe.Print(retrievalCostLines(report, ""))
			termsafe.Print(egressLines(egress, cargoconfig.ClientBucketRegion(s3Client, bucket)))
			termsafe.Printf("   Output directory:  %s\n", outputDir)

			return keptGoneRetry(restoreOutcomeError(stats), stats, "run the restore again")
		},
	}

	cmd.Flags().StringVar(&hash, "hash", "", "MD5 content hash of the file to restore")
	cmd.Flags().StringArrayVar(&filePaths, "file", nil, "File path(s) to restore (repeatable): the recorded path, a unique path suffix, or a unique file name")
	cmd.Flags().StringVar(&gitCommit, "git-commit", "", "Restore all files from this git commit SHA")
	cmd.Flags().StringVar(&dvcStage, "dvc-stage", "", "Restore all files produced by this DVC pipeline stage")
	cmd.Flags().BoolVar(&all, "all", false, "Restore every file recorded in the upload's manifest (disaster recovery); cannot be combined with --hash/--file/--git-commit/--dvc-stage")
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().Int64Var(&cacheGB, "cache-gb", 10, cacheGBUsage)
	deprecateCacheGB(cmd)
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output restore statistics as JSON")
	cmd.Flags().StringVar(&tier, "tier", "", "Glacier retrieval tier: expedited (1-5 min; not for DEEP_ARCHIVE), standard (default; 3-5 h, Deep Archive within 12 h), bulk (5-12 h, Deep Archive within 48 h)")
	cmd.Flags().BoolVar(&wait, "wait", false, "Block until Glacier restoration completes before downloading")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be restored without downloading")
	cmd.Flags().Float64Var(&maxRestoreCost, "max-restore-cost", 0, maxRestoreCostUsage)
	cmd.Flags().Int32Var(&restoreDays, "restore-days", 7, restoreDaysUsage)
	cmd.Flags().BoolVar(&noVerify, "no-verify", false, "Skip restore-time checksum verification (faster, but won't detect corrupted stored data)")
	cmd.Flags().BoolVar(&flatten, "flatten", false, "Write restored files by basename into the output dir instead of recreating their directory structure")
	existing.add(cmd)
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "Restore a version of this dataset (S3_URL is then the bucket/prefix); see 'cargoship dataset list'")
	cmd.Flags().IntVar(&version, "version", 0, "With --dataset-id: the version ordinal to restore (default: latest)")
	cmd.Flags().StringVar(&asOfStr, "as-of", "", "With --dataset-id: restore the newest version made on or before this day (YYYY-MM-DD, in the local time zone)")
	addAllowRelocatedFlag(cmd, &allowRelocated)
	addTrustPlaintextManifestFlag(cmd, &trustPlaintext)
	addTrustManifestKeyFlag(cmd, &trustKeys)
	addAllowMixedRootsFlag(cmd, &allowMixed, "Restore")

	cmd.AddCommand(newRestoreJobsCmd())
	return cmd
}

// parseAsOf parses an --as-of day, YYYY-MM-DD, as the end of that day in loc,
// so the selection includes every version made on it (#1043). The day is the
// user's: it used to be read as a UTC date, so west of UTC "as of today" could
// pick yesterday's version, or none. An empty s is the zero time (no --as-of).
func parseAsOf(s string, loc *time.Location) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	d, err := time.ParseInLocation("2006-01-02", s, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid --as-of %q (use YYYY-MM-DD): %w", s, err)
	}
	return d.AddDate(0, 0, 1).Add(-time.Nanosecond), nil // inclusive of the whole day
}

// parseVersionFlags checks restore's and browse's --version and --as-of, and
// returns the --as-of time (#1463). They need --dataset-id and can't be
// combined, and the day must parse. These were checked after the AWS config
// had loaded, and a mistake exited 1.
func parseVersionFlags(datasetID string, version int, asOfStr string) (time.Time, error) {
	switch {
	case version < 0:
		return time.Time{}, fmt.Errorf("%w: --version must be 1 or more, got %d", ErrUsage, version)
	case datasetID == "" && (version > 0 || asOfStr != ""):
		return time.Time{}, fmt.Errorf("%w: --version/--as-of require --dataset-id", ErrUsage)
	case version > 0 && asOfStr != "":
		return time.Time{}, fmt.Errorf("%w: --version and --as-of are mutually exclusive", ErrUsage)
	}
	asOf, err := parseAsOf(asOfStr, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %w", ErrUsage, err)
	}
	return asOf, nil
}

// printSlashed says, on w, which file a restore took each target for that
// no file is named as written, found with its `\` read as separators (#1886
// review round 2): on POSIX a name may hold a `\`, so a target copied from a
// Windows writer's listing could name another file than the one it meant.
// slashed is RestoreStats.Slashed, or SlashedTargets for a dry run or a
// selection resolved before the restore (round 3), and did is what was done
// with the file, as "Restored" or "Would restore".
func printSlashed(w io.Writer, did string, slashed []string) {
	for _, s := range slashed {
		_, _ = fmt.Fprintf(w, "⚠️  %s %s: no file is named so as written, so its \\ was read as a separator\n", did,
			termsafe.LineFor(w, s)) // #3008
	}
}

// printCopies says, on w, which copies a restore left out of files that one
// version records under two spellings of its source root, and which copy of
// each it wrote instead (#1972). stats.Copies names a capped number of them,
// each on its row (#3008), as the dry run's copiesPlan prints them (#2938).
func printCopies(w io.Writer, stats *manifest.RestoreStats) {
	if stats.CopiesLeftOut == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "⚠️  Left out %d copy(ies) of files a version records under two spellings of its source root, "+
		"writing one copy of each:\n", stats.CopiesLeftOut)
	for _, c := range stats.Copies {
		_, _ = fmt.Fprintf(w, "     %s\n", termsafe.LineFor(w, c))
	}
	if more := stats.CopiesLeftOut - int64(len(stats.Copies)); more > 0 {
		_, _ = fmt.Fprintf(w, "     and %d more\n", more)
	}
}

// printSuperseded reports, on stdout, files a restore didn't write because
// a newer version's file took their path (#1043). Since #1433 that happens
// only with --newest-name-wins; without it the restore is refused. #2069
// review (a44ff): it gives the refusal's reason,
// manifest.SupersededDifference, which on Windows includes trailing dots and
// spaces (#1621 item 1).
func printSuperseded(stats *manifest.RestoreStats) {
	printSupersededTo(termsafe.Stdout(), stats)
}

// printSupersededTo is printSuperseded on w, each path on its row (#3008).
func printSupersededTo(w io.Writer, stats *manifest.RestoreStats) {
	if stats.Superseded == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "   Older names kept out: %d (--newest-name-wins: each differs from a newer version's name only in %s, "+
		"which this destination can't tell apart; a rename, or two files)\n", stats.Superseded, manifest.SupersededDifference)
	for _, p := range stats.SupersededPaths {
		_, _ = fmt.Fprintf(w, "     %s\n", termsafe.LineFor(w, p))
	}
}

// linesFor joins names with ", ", each as termsafe.LineFor writes it to w,
// so a list of names printed on one line stays on it (#3008).
func linesFor(w io.Writer, names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = termsafe.LineFor(w, n)
	}
	return strings.Join(out, ", ")
}

// allFilePaths returns every file path recorded in the manifest (the stored paths
// `restore --file` expects), one per file entry, so a split file's once per
// part. Used by `restore --all` for whole-upload disaster recovery, through
// SelectiveExtractor.DistinctTargets (#2714 review round 3).
// SelectiveExtractor.restorePath strips SourcePath for the on-disk layout.
func allFilePaths(m *manifest.Manifest) []string {
	paths := make([]string, 0, len(m.Files))
	for _, f := range m.Files {
		paths = append(paths, f.Path)
	}
	return paths
}

// resolveEffectiveManifest downloads the manifest for uploadID and, when it is
// an incremental-sync delta (PreviousManifestID set), resolves the chain into
// the full effective dataset (newest-wins per path + deletion tombstones), so
// the caller sees every current file — not just that version's delta (#552).
// It prints nothing, for callers whose stdout is machine-readable (dvc --json);
// loadEffectiveManifest is the same with progress output.
//
// Every command that reads one version's files goes through here — restore,
// browse, download, shell and dvc — so they can't diverge on chain handling;
// download, shell and dvc used to read only the delta (#975). `verify`
// deliberately uses ResolveChain directly (it validates each version).
//
// allowRelocated is --allow-relocated (#1426): a manifest recording another
// upload ID is refused without it (see readUploadManifest).
func resolveEffectiveManifest(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, actualPrefix, uploadID string,
	allowRelocated bool) (*manifest.Manifest, effectiveSource, error) {
	// #2132: these commands write nothing of the upload, so they read one a
	// release before v0.44.0 stored for s3://b//p, under /p/.
	m, src, err := readUploadManifest(ctx, s3Client, kmsClient, bucket, actualPrefix, uploadID,
		manifest.DownloadOptions{AllowRelocated: allowRelocated, RootedLocation: true})
	if err != nil {
		return nil, effectiveSource{}, fmt.Errorf("failed to load manifest: %w", err)
	}
	es := effectiveSource{relocatedFrom: src.RelocatedFrom, own: m, form: src}
	srcs := map[string]manifest.ManifestSource{m.UploadID: src}
	if m.PreviousManifestID == "" {
		es.chain = manifest.NewReadChain(actualPrefix, []*manifest.Manifest{m}, srcs)
		es.mixedRoots = mixedRootsOf([]*manifest.Manifest{m}, m) // #1713 review: a compacted chain
		return m, es, nil
	}
	fetch := func(ctx context.Context, prevID string) (*manifest.Manifest, error) {
		pm, psrc, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, kmsClient, bucket, actualPrefix, prevID,
			manifest.DownloadOptions{RootedLocation: true})
		if err == nil {
			srcs[prevID] = psrc
		}
		return pm, err
	}
	chain, err := manifest.ResolveChain(ctx, m, fetch)
	if err != nil {
		return nil, es, fmt.Errorf("failed to resolve incremental version chain: %w", err)
	}
	es.chained = true
	es.chain = manifest.NewReadChain(actualPrefix, chain, srcs)
	eff := manifest.MergeChain(chain)
	es.mixedRoots = mixedRootsOf(chain, eff) // #1713
	return eff, es, nil
}

// effectiveSource is how resolveEffectiveManifest arrived at its manifest.
type effectiveSource struct {
	chained       bool   // an incremental chain was resolved
	relocatedFrom string // the upload ID the manifest records, when re-rooted (#1426)

	// own is the version's manifest as stored: for an incremental version,
	// its delta, which list and info report beside the whole dataset (#1433).
	// It is set whenever the manifest was read, even when the chain then
	// failed to resolve.
	own  *manifest.Manifest
	form manifest.ManifestSource // which manifest object it was read from (#1039)

	// chain is the versions resolved, for the guard a read goes through
	// (#1615); set whenever the manifest resolved.
	chain *manifest.ReadChain

	// mixedRoots is how the dataset's files don't share one source root
	// (#1713); its zero value when they do.
	mixedRoots mixedRoots
}

// mixedRoots is how the files of an upload's dataset don't share one source
// root (#1713): the roots its chain's versions record, when they differ, or,
// when they agree, the files the merged dataset holds outside the root it
// records. That is what's left of a chain of two roots once a prune compacts
// it into one manifest (#1713 review), which MixedSourceRoots sees as one
// version.
type mixedRoots struct {
	roots   []manifest.ChainRoot // manifest.MixedSourceRoots
	outside manifest.OutsideRoot // manifest.OutsideSourceRoot, when roots is nil
}

// mixedRootsOf is chain's mixedRoots; eff is the dataset it merges to
// (manifest.MergeChain, or the one version itself).
func mixedRootsOf(chain []*manifest.Manifest, eff *manifest.Manifest) mixedRoots {
	if roots := manifest.MixedSourceRoots(chain); roots != nil {
		return mixedRoots{roots: roots}
	}
	return mixedRoots{outside: manifest.OutsideSourceRoot(eff)}
}

// any reports whether the files don't share one root.
func (mr mixedRoots) any() bool { return len(mr.roots) > 0 || mr.outside.Files > 0 }

// filesCount is "1 file" or "N files".
func filesCount(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

// warning is what a reader says of upload uploadID when its files don't
// share one root, naming each root and the versions that record it, or the
// root its manifest records and a file outside it; "" when they do. w is
// where it is printed: each name is on one line where w is terminal-safe
// (#2938, termsafe.LineFor).
func (mr mixedRoots) warning(w io.Writer, uploadID string) string {
	line := func(s string) string { return termsafe.LineFor(w, s) }
	var b strings.Builder
	switch {
	case len(mr.roots) > 0:
		_, _ = fmt.Fprintf(&b, "⚠️  Upload %s's version chain records %d source roots, so its versions' files don't share one "+
			"root (#1713):\n", uploadID, len(mr.roots))
		for _, r := range mr.roots {
			_, _ = fmt.Fprintf(&b, "     %s: %s\n", line(r.SourcePath), strings.Join(r.UploadIDs, ", "))
		}
		_, _ = fmt.Fprintf(&b, "   Files are matched by their whole path, so a file a newer version replaced under another root "+
			"is still in the dataset, and a restore writes the files of every root but %s under their whole path.\n",
			line(mr.roots[0].SourcePath))
	case mr.outside.Files > 0:
		_, _ = fmt.Fprintf(&b, "⚠️  Some of upload %s's files aren't under the source root it records, %s: %s outside it, "+
			"such as %s (#1713). Its versions were uploaded from different directories and merged into one manifest, as a "+
			"prune that compacts them does.\n", uploadID, line(mr.outside.SourcePath), filesCount(mr.outside.Files), line(mr.outside.First))
		_, _ = fmt.Fprintf(&b, "   Files are matched by their whole path, so a file a newer version replaced under another root "+
			"is still in the dataset, and a restore writes the files outside %s under their whole path.\n",
			line(mr.outside.SourcePath))
	}
	return b.String()
}

// refusal is the refusal to verb (restore, download) upload uploadID, whose
// files don't share one root, without --allow-mixed-roots; hint says how to
// go ahead.
func (mr mixedRoots) refusal(verb, uploadID, hint string) error {
	if len(mr.roots) == 0 {
		return fmt.Errorf("refusing to %s upload %s: some of its files aren't under the source root it records (%s): %s "+
			"outside it, such as %s. Its versions were uploaded from different directories and merged into one manifest, "+
			"so a %s would bring back files a newer version replaced and write those files under their whole path; %s",
			verb, uploadID, mr.outside.SourcePath, filesCount(mr.outside.Files), mr.outside.First, verb, hint)
	}
	return fmt.Errorf("refusing to %s upload %s: its version chain records %d source roots (%s), so a %s would "+
		"bring back files a newer version replaced and write an older root's files under their whole path; %s",
		verb, uploadID, len(mr.roots), mr.named(), verb, hint)
}

// named is each root and the versions that record it, for a refusal.
func (mr mixedRoots) named() string {
	named := make([]string, len(mr.roots))
	for i, r := range mr.roots {
		named[i] = fmt.Sprintf("%s in %s", r.SourcePath, strings.Join(r.UploadIDs, ", "))
	}
	return strings.Join(named, "; ")
}

// outsideRefusal is the refusal to verb (download, export) upload uploadID
// without --allow-mixed-roots when sel, the files it would write (what:
// "the files selected"), holds some outside the source root its version
// records (#1735 review). Such a file may be a copy a newer version replaced,
// and is placed (its .dvc file, for export) under its whole path. hint says
// how to go ahead.
func (mr mixedRoots) outsideRefusal(verb, uploadID, what string, sel manifest.OutsideRoot, hint string) error {
	return mr.outsideRefusalOf(verb, uploadID, what, sel, true, hint)
}

// outsideRefusalOf is outsideRefusal, which says where the files would be
// placed only when writes is set: the archive shell's cat and head write
// nothing (#2411 review).
func (mr mixedRoots) outsideRefusalOf(verb, uploadID, what string, sel manifest.OutsideRoot, writes bool, hint string) error {
	count := fmt.Sprintf("%d of %s are", sel.Files, what)
	if sel.Files == 1 {
		count = "1 of " + what + " is"
	}
	why := "its versions were uploaded from different directories and merged into one manifest"
	if len(mr.roots) > 0 {
		why = fmt.Sprintf("its version chain records %d source roots (%s)", len(mr.roots), mr.named())
	}
	placed := ""
	if writes {
		placed = ", and is placed under its whole path"
	}
	return fmt.Errorf("refusing to %s upload %s: %s outside the source root its version records (%s), such as %s, as %s. "+
		"Files are matched by their whole path, so such a file may be a copy a newer version replaced%s; %s",
		verb, uploadID, count, sel.SourcePath, sel.First, why, placed, hint)
}

// readGuard returns the guard a reader reads the upload's data through
// (#1560, #1581): a read of data whose plaintext manifest, or a plaintext
// manifest of its chain, isn't stored under the data's KMS key fails, so
// nothing is written from it (#1615); so does one through an encrypted
// manifest sealed under a key that isn't shown to be the dataset's (#2300).
// trust is --trust-plaintext-manifest, and keys --trust-manifest-key.
// aliases resolves a KMS alias a version's manifest records its data under
// (#2582 review round 2, B1): the reader's KMS client.
func (es effectiveSource) readGuard(c manifest.S3ObjectReader, aliases manifest.KeyDescriber, bucket, prefix,
	uploadID string, trust bool, keys []string) *manifest.ManifestStorageGuard {
	return manifest.NewManifestStorageGuard(c, bucket, prefix, uploadID).Chain(es.chain).FailReads().Trust(trust).
		TrustKeys(keys).AliasResolver(aliases)
}

// readUploadManifest reads upload uploadID's manifest under bucket and
// prefix with opts, decrypting it when needed. It is how every command that
// names an upload by its URL reads it (#1426), and opts.RootedLocation reads
// one under the location a release before v0.44.0 stored it in (#2132).
//
// The manifest must record uploadID. One that records another upload ID is a
// copy or a move of that upload, and the keys it names are that upload's:
// read as uploadID, verify --deep checked the original's objects and delete
// removed them. It is refused, with exit 1, unless opts.AllowRelocated
// (--allow-relocated) is set; then its keys under the recorded upload are
// re-rooted at uploadID, and src.RelocatedFrom names the recorded ID.
func readUploadManifest(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID string,
	opts manifest.DownloadOptions) (*manifest.Manifest, manifest.ManifestSource, error) {
	m, src, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, kmsClient, bucket, prefix, uploadID, opts)
	if errors.Is(err, manifest.ErrUploadIDMismatch) {
		return nil, src, fmt.Errorf("%w; re-run with --allow-relocated to read it as upload %s, from its own objects under uploads/%s/",
			err, uploadID, uploadID)
	}
	return m, src, err
}

// relocatedNote is the warning a command prints for upload uploadID, read with
// --allow-relocated, whose manifest records the upload ID from (#1426); ""
// when from is "", a manifest that records its own.
func relocatedNote(uploadID, from string) string {
	if from == "" {
		return ""
	}
	return fmt.Sprintf("⚠️  Upload %s's manifest records upload ID %s: it was copied or moved from that upload (--allow-relocated).\n"+
		"   Its objects are read under uploads/%s/, not upload %s's.\n", uploadID, from, uploadID, from)
}

// rootedNote says where upload uploadID is stored when its manifest src was
// read under "/p/uploads/", where a release before v0.44.0 stored an upload to
// s3://b//p (#2132), or under "/p//uploads/", where its sync stored one to
// s3://b//p/ (#2545); "" otherwise. Its objects are read there, as that
// release stored them, though the location named before the read is the
// current one.
func rootedNote(uploadID string, src manifest.ManifestSource) string {
	if !src.Rooted {
		return ""
	}
	// #2139 review L2: cut as stored. path.Dir cleans "//", so a /x//y
	// upload was said to be under /x/y/.
	root := src.Key[:max(strings.LastIndex(src.Key, "/"), 0)]
	prefix := strings.TrimSuffix(root, "/uploads/"+uploadID)
	kept := "it kept the slash after the bucket (#2132)"
	if strings.HasSuffix(prefix, "/") {
		kept = "its sync kept the slash after the bucket, and the one at the end (#2545)"
	}
	return fmt.Sprintf("ℹ️  Upload %s is stored under s3://%s/%s/, where a release before v0.44.0 stored an upload to "+
		"s3://%s/%s: %s. It is read there.\n", uploadID, src.Bucket, root, src.Bucket, prefix, kept)
}

// addAllowRelocatedFlag adds --allow-relocated, for a command that reads an
// upload named by its URL (#1426).
func addAllowRelocatedFlag(cmd *cobra.Command, v *bool) {
	cmd.Flags().BoolVar(v, "allow-relocated", false,
		"Read an upload copied or moved here whose manifest records another upload ID, from its own objects "+
			"(keys under the recorded upload's uploads/<id>/ are read under this upload's)")
}

// addAllowMixedRootsFlag adds --allow-mixed-roots (#1713), for a command that
// writes a version's files; verb begins its help ("Restore", "Download").
func addAllowMixedRootsFlag(cmd *cobra.Command, v *bool, verb string) {
	cmd.Flags().BoolVar(v, "allow-mixed-roots", false,
		verb+" a version whose chain's versions were uploaded from different source directories, or a prune "+
			"compacted such a chain: files a newer version replaced come back, and an older directory's files are "+
			"written under their whole path")
}

// loadEffectiveManifest is resolveEffectiveManifest with progress output on
// stdout.
func loadEffectiveManifest(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, actualPrefix, uploadID string,
	allowRelocated bool) (*manifest.Manifest, effectiveSource, error) {
	return loadEffectiveManifestTo(ctx, termsafe.Stdout(), s3Client, kmsClient, bucket, actualPrefix, uploadID, allowRelocated)
}

// loadEffectiveManifestTo is loadEffectiveManifest with its progress lines
// written to w (stderr for a --json run, #894).
func loadEffectiveManifestTo(ctx context.Context, w io.Writer, s3Client *s3.Client, kmsClient *kms.Client, bucket, actualPrefix, uploadID string,
	allowRelocated bool) (*manifest.Manifest, effectiveSource, error) {
	_, _ = fmt.Fprintf(w, "📥 Loading manifest: %s\n", uploadURL(bucket, actualPrefix, uploadID))
	m, es, err := resolveEffectiveManifest(ctx, s3Client, kmsClient, bucket, actualPrefix, uploadID, allowRelocated)
	if err != nil {
		return nil, es, err
	}
	_, _ = fmt.Fprint(w, relocatedNote(uploadID, es.relocatedFrom))
	_, _ = fmt.Fprint(w, rootedNote(uploadID, es.form))
	_, _ = fmt.Fprint(w, es.mixedRoots.warning(w, uploadID))
	if es.chained {
		_, _ = fmt.Fprintf(w, "🔗 Resolved incremental version chain: %d files across the full dataset\n\n", m.TotalFiles)
	} else if m.IsDirectUpload() {
		_, _ = fmt.Fprintf(w, "✅ Manifest loaded: %d files, %s\n\n", m.TotalFiles, manifest.DirectStorageLabel) // #1310
	} else {
		_, _ = fmt.Fprintf(w, "✅ Manifest loaded: %d files, %d chunks\n\n", m.TotalFiles, m.TotalChunks)
	}
	return m, es, nil
}

// downloadedLine is a restore summary's count of the objects it fetched:
// chunks, or for a direct upload the files' own objects (#1310).
func downloadedLine(m *manifest.Manifest, n int64) string {
	if m.IsDirectUpload() {
		return fmt.Sprintf("   Objects downloaded: %d\n", n)
	}
	return fmt.Sprintf("   Chunks downloaded: %d\n", n)
}

// chunkRestorer returns the Glacier restorer for the chunks se restores. It
// also looks for a chunk at its other locations, as se's downloads do, so an
// archive synced to a slashed prefix (#1105), or one with chunks where an
// earlier release's resolution named them (#1637), passes the pre-flight.
//
// #2148: it judges each archived chunk through guard, the guard se reads
// through, by what the chunk's HEAD found, and leaves out of the retrieval
// and its estimate each one whose read the guard refuses. A later read of
// one fails with that refusal, as guard fails reads (readGuard), and sends
// no request. #2458: and each chunk in GLACIER_IR or an IA class, whose read
// S3 bills, which was priced, counted against the cap and read before.
func chunkRestorer(c s3pkg.GlacierS3Client, days int32, se *manifest.SelectiveExtractor,
	guard *manifest.ManifestStorageGuard) *s3pkg.GlacierRestorer {
	gr := s3pkg.NewGlacierRestorer(c, days)
	gr.AltKeys = se.AlternateObjectKeys
	// #1391: the retrieval estimate, and the --max-restore-cost cap, are net
	// of the config file's contract pricing.
	gr.Contract = userContract()
	gr.Refuse = func(ctx context.Context, o s3pkg.GlacierObjectInfo) error {
		return guard.JudgeStored(ctx, o.Key, manifest.ObjectEncryption{Algorithm: o.ServerSideEncryption, KMSKeyID: o.SSEKMSKeyID},
			o.LastModified)
	}
	return gr
}

// retrievalNote is the list and savings note after a net retrieval cost, ""
// when nothing was saved (#1391).
func retrievalNote(report *s3pkg.AccessibilityReport) string {
	if a := report.RetrievalListNet; a.Savings != 0 {
		return fmt.Sprintf(" net (list $%.4f, savings $%.4f)", a.ListCost, a.Savings)
	}
	return ""
}

// retrievalNoFee is, for each class report priced whose retrieval S3 doesn't
// bill, in the order first seen, what a restore says of it (#1535):
// "INTELLIGENT_TIERING retrieval: no fee, verified 2026-12-04". Its $0 is S3's
// price, not one CargoShip lacks.
func retrievalNoFee(report *s3pkg.AccessibilityReport) []string {
	var notes []string
	for _, name := range report.RetrievalClasses {
		if note := pricingfallback.NoFeeNote(cargoconfig.StorageClass(name)); note != "" {
			notes = append(notes, name+" retrieval: "+note)
		}
	}
	return notes
}

// retrievalNoFeeJSON is retrievalNoFee for --json: each such class, with the
// day its no-fee was verified, or nil when there is none.
func retrievalNoFeeJSON(report *s3pkg.AccessibilityReport) map[string]string {
	var out map[string]string
	for _, name := range report.RetrievalClasses {
		if verified, ok := pricingfallback.NoRetrievalFee(cargoconfig.StorageClass(name)); ok {
			if out == nil {
				out = map[string]string{}
			}
			out[name] = verified
		}
	}
	return out
}

// retrievalCostLines are a restore summary's retrieval cost: the net cost,
// retrievalNote, and suffix (" (Standard tier)"), then a line for each class
// S3 retrieves for nothing (#1535). They are "" when the restore retrieved
// nothing that S3 bills or says is free.
func retrievalCostLines(report *s3pkg.AccessibilityReport, suffix string) string {
	free := retrievalNoFee(report)
	if report.EstimatedCostUSD <= 0 && len(free) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "   Retrieval cost:    $%.4f USD%s%s\n", report.EstimatedCostUSD, retrievalNote(report), suffix)
	for _, note := range free {
		fmt.Fprintf(&b, "                      %s\n", note)
	}
	return b.String()
}

// checkGlacierFlags refuses a --restore-days or --max-restore-cost the run
// would have changed without a word (#1651), before any S3 request. Days of 0
// or less became the default 7 (NewGlacierRestorer). A cap of 0 or less turned
// the cap off, so a user who meant "spend nothing" had no cap; unset is still
// no cap. An infinite cap is no cap either, so it is refused the same way.
func checkGlacierFlags(cmd *cobra.Command, days int32, maxCost float64) error {
	if days < 1 {
		return fmt.Errorf("%w: --restore-days must be 1 or more, got %d", ErrUsage, days)
	}
	if !cmd.Flags().Changed("max-restore-cost") {
		return nil
	}
	switch {
	case math.IsInf(maxCost, 1):
		return fmt.Errorf("%w: --max-restore-cost must be a finite amount; omit the flag for no cap (got %v)", ErrUsage, maxCost)
	case !(maxCost > 0): // NaN too
		return fmt.Errorf("%w: --max-restore-cost must be more than 0; omit the flag for no cap (got %v)", ErrUsage, maxCost)
	}
	return nil
}

// maxCacheGB is the largest --cache-gb whose size in bytes fits in an int64:
// 8589934591.
const maxCacheGB = math.MaxInt64 >> 30

// checkCacheGB refuses a --cache-gb the chunk cache can't use (#1651): one
// below 0, or so large its bytes overflow (past maxCacheGB), became the
// default 10 GB (manifest.NewChunkCache). 0 is the default. Where cmd's flag
// is deprecated, because its restore keeps no cache (#2008), a bad value is
// still refused, as v0.51.1 refused it, but the refusal says the flag has no
// effect there rather than what size the cache must be (#2024).
func checkCacheGB(cmd *cobra.Command, gb int64) error {
	if gb >= 0 && gb <= maxCacheGB {
		return nil
	}
	if f := cmd.Flags().Lookup("cache-gb"); f != nil && f.Deprecated != "" {
		bound := "0 or more"
		if gb > maxCacheGB {
			bound = fmt.Sprintf("%d or less", int64(maxCacheGB))
		}
		return fmt.Errorf("%w: --cache-gb has no effect on %s, which keeps no chunk cache (#2008); omit the flag (got %d, and a value given must still be %s)",
			ErrUsage, cmd.CommandPath(), gb, bound)
	}
	if gb < 0 {
		return fmt.Errorf("%w: --cache-gb must be 0 (the default, 10 GB) or more, got %d", ErrUsage, gb)
	}
	return fmt.Errorf("%w: --cache-gb must be %d or less (the most GB whose bytes fit in 64 bits), got %d", ErrUsage, int64(maxCacheGB), gb)
}

// Help texts of the flags checkGlacierFlags and checkCacheGB check.
const (
	restoreDaysUsage    = "Days to keep a Glacier restored copy available (1 or more)"
	maxRestoreCostUsage = "Abort if the estimated retrieval cost exceeds this USD amount (more than 0; default: no cap)"
	cacheGBUsage        = "LRU chunk cache size in GB (0 = default 10 GB)"
	// cacheGBDeprecated is --cache-gb's deprecation where a restore is one
	// call (#2008): restore, browse and restore jobs download.
	cacheGBDeprecated = "it has no effect: a restore reads each object it needs once, and keeps none in memory once " +
		"its files are written (#2008); shell's --cache-gb still sizes its cache"
)

// oneCallExtractor is the extractor of a command whose restore is one call:
// restore, download, browse and restore jobs download. It keeps no cache
// (#2008). The call reads each object it needs once, so a cache saved it
// nothing, and it kept every object the call read whole: memory that grew
// with the restore, up to --cache-gb (10 GB by default).
func oneCallExtractor(m *manifest.Manifest, storage manifest.S3Downloader) *manifest.SelectiveExtractor {
	return manifest.NewSelectiveExtractor(m, storage, 0)
}

// deprecateCacheGB marks cmd's --cache-gb deprecated (#2008): its restore is
// one call, and keeps no cache. The flag is still accepted, and checked, so a
// script that passes it runs, with a warning on stderr.
func deprecateCacheGB(cmd *cobra.Command) {
	_ = cmd.Flags().MarkDeprecated("cache-gb", cacheGBDeprecated)
}

// dryRunUnchecked ends a dry run's summary (#2128). A restore is refused as
// a whole for two files at one path at the destination (#908, #2071), an
// older version's name for a newer version's file (#1043), or, under the
// default policy, files already there (#915). Some of these are decided by
// probes of the destination with files, which a dry run doesn't write, so
// it says it didn't make them, and that the restore makes them first. #2146:
// the rest it decides (planRefusal), and says on stderr. On Windows that
// leaves out whether a destination that isn't there can be created, which
// the restore finds as it creates it (manifest.DryRunRefusal, #2146 review,
// I1), and whether one that is can be written in, which a restore that
// requests a retrieval finds as it writes there (#2459).
const dryRunUnchecked = "   Not checked:       whether the destination ignores case or Unicode normalization, or, on Windows, makes " +
	"8.3 short names\n" +
	"                      or can be created when it isn't there, or written in;\n" +
	"                      the restore probes it with files before it requests a retrieval or writes anything\n"

// dryRunReadRefusal is, for a dry run of verb ("restore", "download"), what
// the run's reads would end it with, and nil when they would read
// everything (#2617). The guard the run reads through refused nothing in a
// dry run, as it judges the manifests as the data is read: the dry run
// exited 0 with a full plan for a version the run refuses.
//
// It judges each object the run would read, objects, as their HEADs found
// them, as the run's read of each judges it (JudgeStored), and no other
// (the #2634 review). It judged the whole chain, as plain verify does
// (CheckHead), but the run judges each read: through a version refused for
// its data under a KMS key it reads the data outside KMS, which shows
// nothing of a plaintext manifest, so a run of only such files exits 0 and
// its dry run exited 1. prejudged are the objects a restore's pre-flight
// judged already, and refused (glacierPreflight).
//
// It is the run's refusal, as readRefusal gives it, after printing on w the
// guard's notes. Else, when a check failed without a refusal (a HEAD of a
// manifest that failed), it is that failure: the run fails the read of
// such an object, and the files in it, and exits 1 too.
func dryRunReadRefusal(ctx context.Context, w io.Writer, storage *manifest.ManifestStorageGuard, verb string,
	objects []s3pkg.GlacierObjectInfo, prejudged []s3pkg.RefusedObject) error {
	var failed []error
	for _, r := range prejudged {
		failed = append(failed, r.Err)
	}
	for _, o := range objects {
		enc := manifest.ObjectEncryption{Algorithm: o.ServerSideEncryption, KMSKeyID: o.SSEKMSKeyID}
		if err := storage.JudgeStored(ctx, o.Key, enc, o.LastModified); err != nil {
			failed = append(failed, err)
		}
	}
	if err := readRefusal(w, storage, verb, 0, ""); err != nil {
		return err
	}
	if len(failed) > 0 {
		return fmt.Errorf("%s would fail its reads of %d object(s), which couldn't be checked: %w", verb, len(failed),
			errors.Join(failed...))
	}
	return nil
}

// dryRunObjects is the HEADs, through gr, of the objects in bucket a dry run
// of a read of targets of se to destDir would read: none of the files the
// destination refuses, nor of those --skip-existing keeps (the #2634
// review), nor, under --newest-name-wins, of a name every answer of the
// destination's probes supersedes: those of RetrievedTargets, the one key
// set a restore uses (#3185 round 3). A destDir of "" refuses and keeps
// nothing.
func dryRunObjects(ctx context.Context, gr *s3pkg.GlacierRestorer, bucket string, se restoreTargets, targets []string,
	destDir string) (*s3pkg.AccessibilityReport, error) {
	read := targets
	if destDir != "" {
		read = se.RetrievedTargets(targets, destDir)
	}
	keys := se.ChunkKeysForPaths(read)
	if len(keys) == 0 {
		return &s3pkg.AccessibilityReport{}, nil
	}
	report, err := gr.Check(ctx, bucket, keys, "")
	if err != nil {
		return nil, fmt.Errorf("look at the objects the run would read: %w", err)
	}
	return report, nil
}

// dryRunExit is a dry run's error for refused, dryRunReadRefusal's: it
// exits 1, as the run would (#2617).
func dryRunExit(refused error) error {
	if refused == nil {
		return nil
	}
	return fmt.Errorf("dry run: %w", refused)
}

// dryRunRefusal is what a dry run says of a restore's refusal as a whole,
// past its copies' (copiesPlan, #2146): refused, the refusal the restore
// makes whatever its probes of the destination answer, or may, one it makes
// for some of their answers. Both are nil when it refuses for none.
type dryRunRefusal struct {
	refused error
	may     *manifest.ConditionalRefusal
}

// planRefusal is the dryRunRefusal of a restore of targets through se to
// destDir, decided without writing there (manifest.DryRunRefusal). One
// whose copies refuse it is refused for them first, as copies says, so it
// says nothing more. #2459: one that retrieves, which requests a Glacier
// retrieval first, is refused for a directory it can't write files in
// too, before it requests one (manifest.DryRunRetrievalRefusal).
func planRefusal(se *manifest.SelectiveExtractor, copies copiesPlan, targets []string, destDir string,
	retrieves bool) dryRunRefusal {
	if copies.refusal != nil {
		return dryRunRefusal{}
	}
	refusal := se.DryRunRefusal
	if retrieves {
		refusal = se.DryRunRetrievalRefusal
	}
	err := refusal(targets, destDir)
	var may *manifest.ConditionalRefusal
	if errors.As(err, &may) {
		return dryRunRefusal{may: may}
	}
	return dryRunRefusal{refused: err}
}

// print says on w that the restore would refuse, or may, and why: each
// refusal it may make, the next one for when the last one's condition
// doesn't hold (the #2448 review, round 3, N1a).
func (r dryRunRefusal) print(w io.Writer) {
	if r.refused != nil {
		_, _ = fmt.Fprintf(w, "⚠️  Would refuse: %s\n", refusalReason(r.refused))
	}
	lead := "May refuse"
	for may := r.may; may != nil; may = may.Otherwise {
		_, _ = fmt.Fprintf(w, "⚠️  %s, if %s: %s\n", lead, may.If, refusalReason(may.Err))
		lead = "Otherwise, may refuse"
	}
}

// addTo sets a --json dry run's would_refuse in out to the reason the
// restore would refuse, whatever its probes answer. One it may refuse, for
// some answers, is may_refuse instead, with the answers it is made for
// ("if") and its reason (#2146 review, N1), so that would_refuse stays a
// refusal the restore makes. may_refuse lists each refusal it may make, in
// order: the restore makes the first whose answers hold, and none when
// none do (the #2448 review, round 3, N1a).
func (r dryRunRefusal) addTo(out map[string]any) {
	if r.refused != nil {
		out["would_refuse"] = refusalReason(r.refused)
	}
	var may []map[string]string
	for c := r.may; c != nil; c = c.Otherwise {
		may = append(may, map[string]string{"if": c.If, "reason": refusalReason(c.Err)})
	}
	if may != nil {
		out["may_refuse"] = may
	}
}

// restoreTargets is what a restore's pre-flight asks of its extractor, a
// *manifest.SelectiveExtractor: the targets the restore fails before it
// fetches anything for them, the chunk keys the rest need, and whether it
// refuses the whole restore (#2128), or a file of it can't be read where it
// is until a listing runs (CompactedRootErr, #2689 review, 2). #3185: and
// it probes the destination of a restore that isn't a dry run first
// (ProbeDestination), so the pre-flight selects the files the restore
// writes by the answers the restore selects them by. Round 2: the chunks it
// retrieves are chosen by no probe's answer (RetrievedTargets).
type restoreTargets interface {
	ProbeDestination(targets []string, destDir string) *manifest.SelectiveExtractor
	UnwritableTargets(targets []string, destDir string) []manifest.RefusedTarget
	SkippedTargets(targets []string, destDir string) []string
	RetrievedTargets(targets []string, destDir string) []string
	WrittenTargets(targets []string, destDir string) []string
	ChunkKeysForPaths(paths []string) []string
	RestoreRefusal(ctx context.Context, targets []string, destDir string) error
	CompactedRootErr(targets []string) error
}

// restoreRun is a restore as its pre-flight checks it: its targets, as se
// resolves them, written under destDir; whether it is a dry run; and whether
// it waits for its retrievals (--wait).
type restoreRun struct {
	se      restoreTargets
	targets []string
	destDir string
	dryRun  bool
	wait    bool
}

// probe has r's extractor ask its probes of r's destination, unless r is a
// dry run, which writes nothing there (#2112), before its pre-flight, and
// keep their answers, by which BatchRestore then selects the files it
// writes too (manifest.SelectiveExtractor.ProbeDestination, #3185).
func (r restoreRun) probe() {
	if !r.dryRun {
		r.se.ProbeDestination(r.targets, r.destDir)
	}
}

// preflight is what a restore's pre-flight found (glacierPreflight): keys,
// the chunks the restore needs, but for those it refused to retrieve
// (report.Refused, #2148), with report, their accessibility and the
// retrieval estimate; refused, the targets it fails before it fetches
// anything for them; and kept, those --skip-existing kept, whose chunks it
// checked only where a file it restores needs them too (#2234). The restore
// reads none of kept's (SetKeptTargets, #2512).
type preflight struct {
	report  *s3pkg.AccessibilityReport
	keys    []string
	refused []manifest.RefusedTarget
	kept    []string
}

// wouldFail is an entry of a --json dry run's would_fail (#2108 review, Low
// 3): a file the restore would fail before it fetches anything for it, by the
// path the manifest records, and why.
type wouldFail struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// addTo sets a --json dry run's would_fail in out: each file the restore
// would fail before it fetches anything for it, with the reason, or [] when
// none would. Its chunks are left out of the dry run's chunks and bytes.
func (p *preflight) addTo(out map[string]any) {
	list := make([]wouldFail, 0, len(p.refused))
	for _, r := range p.refused {
		list = append(list, wouldFail{Path: r.Path, Reason: r.Err.Error()})
	}
	out["would_fail"] = list
	// #2148: and each chunk it wouldn't retrieve or read, as a read of it
	// would be refused, archived or with its read billed (#2458), which is
	// left out of the chunks and the cost.
	chunks := []refusedChunk{}
	if p.report != nil {
		for _, r := range p.report.Refused {
			chunks = append(chunks, refusedChunk{Key: r.Key, Reason: r.Err.Error()})
		}
	}
	out["refused_chunks"] = chunks
}

// refusedChunk is an entry of a --json dry run's refused_chunks (#2148): a
// chunk the restore wouldn't retrieve or read, archived or with its read
// billed (#2458), as its read would be refused, by its key, and why.
type refusedChunk struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// printRefusedChunks says on w which chunks the pre-flight left out of the
// retrieval, as their reads would be refused, or with dryRun would leave out
// (#2148): archived ones, and ones whose reads S3 bills (#2458). It lists
// the first maxListedCopies of them, and why the first was refused, with the
// way past.
func printRefusedChunks(w io.Writer, refused []s3pkg.RefusedObject, dryRun bool) {
	if len(refused) == 0 {
		return
	}
	verb, fail := "aren't retrieved or read", "fail"
	if dryRun {
		verb, fail = "wouldn't be retrieved or read", "would fail"
	}
	_, _ = fmt.Fprintf(w, "⚠️  %d object(s) %s, as a read of each would be refused, so nothing is paid or waited "+
		"for them and their files %s (#2148, #2458):\n", len(refused), verb, fail)
	for i, r := range refused {
		if i == maxListedCopies {
			_, _ = fmt.Fprintf(w, "     and %d more\n", len(refused)-i)
			break
		}
		_, _ = fmt.Fprintf(w, "     %s\n", r.Key)
	}
	_, _ = fmt.Fprintf(w, "   %v\n   💡 %s\n", refused[0].Err, manifestTrustHint(refused[0].Err))
}

// keysPast is the chunk keys targets need, through se, but for those only
// refused targets need, and only skipped ones, the targets --skip-existing
// keeps (#2234). #3185 round 3: `restore jobs download` takes it of
// RetrievedTargets (downloadReads), the key set the restore retrieved, for
// the files its own probe's answers keep, and those it refuses unread.
func keysPast(se restoreTargets, targets []string, refused []manifest.RefusedTarget, skipped []string) []string {
	if len(refused) == 0 && len(skipped) == 0 {
		return se.ChunkKeysForPaths(targets)
	}
	gone := make(map[string]bool, len(refused)+len(skipped))
	for _, r := range refused {
		gone[r.Target] = true
	}
	for _, t := range skipped {
		gone[t] = true
	}
	var rest []string
	for _, t := range targets {
		if !gone[t] {
			rest = append(rest, t)
		}
	}
	return se.ChunkKeysForPaths(rest)
}

// printRefused says on w which files a restore will fail, or with dryRun
// would, before it fetches anything for them, and why: the first
// maxListedCopies of them, as a dry run lists copies, and how many more.
func printRefused(w io.Writer, refused []manifest.RefusedTarget, dryRun bool) {
	if len(refused) == 0 {
		return
	}
	will := "will fail"
	if dryRun {
		will = "would fail"
	}
	// #2112: each line says why, as an 8.3 alias's refusal isn't a name the
	// destination can't create.
	_, _ = fmt.Fprintf(w, "⚠️  %d file(s) %s, so nothing is requested or fetched for them:\n", len(refused), will)
	for i, r := range refused {
		if i == maxListedCopies {
			_, _ = fmt.Fprintf(w, "     and %d more\n", len(refused)-i)
			break
		}
		_, _ = fmt.Fprintf(w, "     %s\n", r.Err)
	}
}

// glacierPreflight checks the chunks a restore, run, needs and applies the
// --max-restore-cost cap (0, its default, is no cap). It sends no RestoreObject: retrieval is
// billed, so it is a separate step (requestGlacierRestores) that a caller takes
// only once the cap and any --dry-run have had their say. Requesting while
// estimating is how both checks came to run after the money was spent (#973).
// Shared by restore and browse.
//
// #2104: the chunks are those run's targets need, but for those only the
// targets it refuses need. A file whose name the destination can't create
// fails before anything is fetched for it (#2072), as does one an 8.3 alias
// would write over a file already there (#2071 step 3, #2112), but a restore
// from Glacier had requested, and paid for, its chunk's retrieval. They are found
// here, in the one pre-flight restore and browse take, so that neither can
// request such a chunk (#2108 review, Low 1). They are named on w where the
// restore won't name them all itself: in a dry run, in one that exits
// without --wait before its retrievals finish, and in one that refuses more
// files than its error lists reasons (outcomeReasons). Otherwise the
// restore fails each with its reason, so the reason is said once (#2108
// review, nit; round 2, Low).
//
// #2234: nor are the chunks only the files --skip-existing keeps need
// (SkippedTargets), which the restore doesn't fetch. It requested and paid
// for a chunk whose every file it then kept. The destination is asked as it
// is then: a file of the restore that is removed before a saved job's
// download fails then, as its chunk wasn't retrieved. #2512: the files it
// kept are returned (preflight.kept), so that the restore keeps them too
// (SetKeptTargets). It decided again which files it keeps, maybe hours
// later under --wait, and read the chunk of one removed since, which it
// hadn't retrieved, or, in GLACIER_IR or an IA class, priced.
//
// #3185 round 2: which chunks it retrieves, counts and prices depends on
// no answer of the destination's probes (RetrievedTargets), as in a dry
// run, so that no write, in this process or a restore jobs download's,
// whatever its probes answer, reads a chunk that wasn't retrieved. What it
// refuses and keeps is decided by run's probes (restoreRun.probe), as the
// restore writes by their answers. So a chunk only a name those answers
// supersede needs may be retrieved, counted and not read.
//
// #2128: a restore that BatchRestore refuses as a whole, before it writes
// anything, was refused only when BatchRestore ran: for a chunk in Glacier,
// after its retrieval was requested, and paid for, and waited on, or saved
// as a job. Such a restore is refused here now, with the same error
// (RestoreRefusal) and the same "restore failed: " restore and browse give
// it, when a chunk it needs isn't readable yet, and not in a
// dry run. Those checks probe the destination with files, and a dry run
// writes nothing. A restore whose chunks are all readable runs BatchRestore
// at once, which refuses it the same way.
//
// #2148: nor are the archived chunks whose reads the guard the restore reads
// through would refuse (#1560): gr judges each by its HEAD (chunkRestorer)
// and leaves it out of the report, but for its Refused list, and of keys. A
// restore had paid to retrieve such a chunk, and waited hours for it or saved
// a job, then refused to write any file from it. They are named on w, and a
// read of one fails with the guard's refusal, so the restore fails their
// files, and is refused, as before, and restores the rest. A chain is judged
// as a whole, as a read judges it: when a version of it is refused, so is
// each chunk under a KMS key, whichever version it is of, and the chunks
// outside KMS are read.
//
// #2458: so are the chunks in GLACIER_IR or an IA class, readable at once
// but billed for each GB read, whose reads the guard would refuse. They were
// priced and counted against the cap, and read, then refused.
func glacierPreflight(ctx context.Context, w io.Writer, gr *s3pkg.GlacierRestorer, bucket string, run restoreRun,
	tier s3pkg.RestoreTier, maxCost float64) (*preflight, error) {
	// #2689 review, 2: before it HEADs a file it can't tell is the dataset's,
	// with why, and the permission that lets it tell.
	if err := run.se.CompactedRootErr(run.targets); err != nil {
		return nil, fmt.Errorf("restore failed: %w (nothing was read, and no retrieval was requested)", err)
	}
	// #3185 round 2: what the restore refuses and keeps, as the restore
	// decides it, by the answers of its probes; what it retrieves, counts and
	// prices, by no answer, so that a write in any process, whatever its
	// probes answer, reads no chunk that wasn't retrieved.
	run.probe()
	refused := run.se.UnwritableTargets(run.targets, run.destDir)
	kept := run.se.SkippedTargets(run.targets, run.destDir)
	keys := run.se.ChunkKeysForPaths(run.se.RetrievedTargets(run.targets, run.destDir))
	report, err := gr.Check(ctx, bucket, keys, tier)
	if err != nil {
		return nil, fmt.Errorf("glacier pre-flight check failed: %w", err)
	}
	// #998: a tier S3 can't use for these chunks is refused before anything
	// is requested, and in a dry run too.
	if err := report.CheckTier(tier); err != nil {
		return nil, fmt.Errorf("%w: --tier: %w", ErrUsage, err)
	}
	warnRetrievalPricing(report)
	if maxCost > 0 && report.EstimatedCostUSD > maxCost {
		// #1535: the chunks S3 retrieves for nothing are counted at $0, and
		// the refusal says so.
		free := ""
		if notes := retrievalNoFee(report); len(notes) > 0 {
			free = "; counted at $0: " + strings.Join(notes, "; ")
		}
		return nil, fmt.Errorf("estimated retrieval cost $%.4f exceeds --max-restore-cost $%.4f; aborting (no retrieval was requested)%s",
			report.EstimatedCostUSD, maxCost, free)
	}
	if !run.dryRun && !report.AllAccessible() {
		if err := run.se.RestoreRefusal(ctx, run.targets, run.destDir); err != nil {
			// As BatchRestore's refusal is given, and saying, as the cost
			// cap does, that nothing was requested (#2128 review).
			return nil, fmt.Errorf("restore failed: %w (no retrieval was requested)", err)
		}
	}
	if run.dryRun || !report.AllAccessible() && !run.wait || len(refused) > outcomeReasons {
		printRefused(w, refused, run.dryRun)
	}
	printRefusedChunks(w, report.Refused, run.dryRun)
	return &preflight{report: report, keys: keysBut(keys, report.Refused), refused: refused, kept: kept}, nil
}

// keysBut is keys without those of refused, which the restore doesn't
// retrieve (#2148): they aren't counted in a dry run's chunks and bytes, nor
// in the egress of what was downloaded.
func keysBut(keys []string, refused []s3pkg.RefusedObject) []string {
	if len(refused) == 0 {
		return keys
	}
	gone := make(map[string]bool, len(refused))
	for _, r := range refused {
		gone[r.Asked] = true
	}
	var rest []string
	for _, k := range keys {
		if !gone[k] {
			rest = append(rest, k)
		}
	}
	return rest
}

// warnRetrievalPricing says on stderr that report's retrieval estimate is
// priced from CargoShip's built-in table, once per class it priced (frozen
// chunks, and GLACIER_IR and IA ones, #1442): CargoShip doesn't read retrieval
// prices from the AWS Price List (#1391). For a class S3 retrieves for
// nothing, INTELLIGENT_TIERING from its archive tiers, it is a note that there
// is no fee and when that was verified (#1535).
func warnRetrievalPricing(report *s3pkg.AccessibilityReport) {
	for _, class := range report.RetrievalClasses {
		pricingfallback.Warn(pricingfallback.Fallback{Class: cargoconfig.StorageClass(class),
			Component: pricingfallback.ComponentRetrieval, Reason: pricingfallback.ReasonNotRead})
	}
}

// requestGlacierRestores starts retrieval of the frozen chunks in report. Call
// it only after glacierPreflight passed and the caller is not in a dry run.
func requestGlacierRestores(ctx context.Context, gr *s3pkg.GlacierRestorer, bucket string, report *s3pkg.AccessibilityReport, tier s3pkg.RestoreTier) error {
	if len(report.Frozen) == 0 {
		return nil
	}
	if err := gr.RequestRestore(ctx, bucket, report, tier); err != nil {
		return fmt.Errorf("glacier restore request failed after %d of %d chunk(s): %w",
			len(report.JustRequested), len(report.Frozen), err)
	}
	return nil
}

// pendingStatus is the --json report of a restore waiting on Glacier (#979).
type pendingStatus struct {
	Status           string  `json:"status"` // always "pending"
	JobID            string  `json:"job_id,omitempty"`
	ChunksPending    int     `json:"chunks_pending"`
	ChunksRequested  int     `json:"chunks_requested"`
	ChunksRefused    int     `json:"chunks_refused,omitempty"` // #2148: left out, as their reads would be refused
	Tier             string  `json:"tier"`
	RetrievalCostUSD float64 `json:"retrieval_cost_usd"`
	Error            string  `json:"error,omitempty"`
}

// restorePendingOutcome reports a restore whose chunks are still archived and
// returns the error that sets its exit code (#979): ErrPending (exit 75) when a
// restore job was saved to finish it with, and a plain failure (exit 1) when
// even that could not be saved, since then nothing records the restore.
func restorePendingOutcome(jsonOutput bool, p pendingStatus, saveErr error) error {
	p.Status = "pending"
	if saveErr != nil {
		p.Error = fmt.Sprintf("could not save a restore job: %v", saveErr)
	}
	if jsonOutput {
		b, err := json.Marshal(p)
		if err != nil {
			return fmt.Errorf("encode pending status: %w", err)
		}
		termsafe.Println(string(b))
	} else {
		termsafe.Printf("\n⏳ %d chunk(s) are not yet accessible; nothing was restored.\n", p.ChunksPending)
	}
	if saveErr != nil {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not save a restore job (%v); re-run this restore once the chunks are accessible.\n", saveErr)
		return fmt.Errorf("%w%s", ErrSilent, p.Error)
	}
	return fmt.Errorf("%w%w", ErrSilent, ErrPending)
}

// restoreBanner is the first line of a restore's summary. It agrees with the
// exit code restoreOutcomeError gives: complete only when no file failed. A
// restore in which some files failed used to print "Restore complete!" above
// its failure count (#1119).
func restoreBanner(stats *manifest.RestoreStats) string {
	switch {
	case stats.Failed == 0:
		return "✅ Restore complete!"
	case stats.Restored == 0:
		return "❌ Restore failed: no files were restored"
	default:
		return fmt.Sprintf("⚠️  Restore incomplete: %d of %d file(s) failed", stats.Failed, stats.Restored+stats.Failed)
	}
}

// restoreOutcomeError converts restore statistics into the command's error
// result, so the exit code reflects what actually happened. BatchRestore counts
// per-file failures and continues rather than returning an error, so without
// this a restore that produced nothing exits 0. (#336)
func restoreOutcomeError(stats *manifest.RestoreStats) error {
	return readOutcomeError(stats, "restore", "restored")
}

// keptGoneRetry is err, the outcome error of a restore that stats counts,
// and, when files --skip-existing kept at its pre-flight were gone by the
// time they would be read (RestoreStats.KeptGone, #2512), how to restore
// them: again, as the pre-flight then judges their objects, prices their
// reads and requests any retrieval they need. The #2536 review, N2 and N3:
// it says so in ErrKeptGone's words, objects judged, as a direct upload's
// files are objects of their own, not chunks.
func keptGoneRetry(err error, stats *manifest.RestoreStats, again string) error {
	if err == nil || stats.KeptGone == 0 {
		return err
	}
	return fmt.Errorf("%w\n%d file(s) that --skip-existing kept when the objects this restore reads were judged had gone "+
		"by the time they would be read, so their objects weren't read: %s to restore them; it then judges their "+
		"objects, prices their reads and requests any retrieval they need first", err, stats.KeptGone, again)
}

// readSignals is how restore and download catch SIGINT and SIGTERM (#2619),
// and browse, restore jobs download and the shell's get (#2661). None caught
// them, so a Ctrl-C killed the process as it wrote a file, and left that
// file's temporary file at the destination, which nothing removed and a
// later sync stored. The signal cancels the run now, which removes the
// temporary files of the files it was writing, and the command exits 130 or
// 143 (readInterruptedError). After the first signal the default handling
// is back, so a second ends the command at once.
type readSignals struct {
	verb, done string // the command's verb ("restore"), and what a file it read is ("restored")
	caught     func() os.Signal
	stop       func()
	// dir is the destination, and again how to finish the run there once
	// it kept files; rerun is how before it did, "" for "run the same
	// command again".
	dir, again, rerun string
	// temp is whether the run reads into a temporary directory of its own,
	// which it removes, as the shell's cat and head do (#2661).
	temp bool
	// stats is the run's read of its files, once it ran.
	stats *manifest.RestoreStats
}

// catchReadSignals starts catching SIGINT and SIGTERM for a run of verb,
// whose files are done when read ("restored"), and returns the context the
// signal cancels.
func catchReadSignals(verb, done string) (context.Context, *readSignals) {
	return catchReadSignalsFrom(context.Background(), verb, done)
}

// catchReadSignalsFrom is catchReadSignals, with the context the signal
// cancels made from parent: the shell's, for a get (#2661).
func catchReadSignalsFrom(parent context.Context, verb, done string) (context.Context, *readSignals) {
	ctx, caught, stop := signalHandler(parent)
	return ctx, &readSignals{verb: verb, done: done, caught: caught, stop: stop}
}

// at records the run's destination, dir, and how a run of the same command
// there under existing finishes what a stopped one began.
func (s *readSignals) at(dir string, existing *existingFileFlags) {
	s.dir = dir
	s.again = againUnder(existing, "run the same command again", "", s.verb+" the rest")
}

// finishBy records the run's destination, dir, and how to finish there what
// a stopped run began: again, once it kept files, and rerun, before it did
// (#2661), as browse, a job's download and the shell's get say each.
func (s *readSignals) finishBy(dir, again, rerun string) {
	s.dir, s.again, s.rerun = dir, again, rerun
}

// scratch records that the run reads into a temporary directory of its own,
// which it removes, as the shell's cat and head do (#2661), and rerun, how
// to run it again.
func (s *readSignals) scratch(rerun string) {
	s.temp, s.rerun = true, rerun
}

// againUnder is how a run of the same command, run, under existing, the
// stopped one's flags, finishes what it began: rest, by keeping the files it
// kept, or by writing them all again under --overwrite. then follows the
// flag a run without one needs, --skip-existing, and comes before what it
// does (" and select the files again", for browse's).
func againUnder(existing *existingFileFlags, run, then, rest string) string {
	switch {
	case existing.overwrite:
		return run + then + ", which writes them all again"
	case existing.skip:
		return run + then + " to " + rest
	}
	return run + " with --skip-existing, which keeps them," + then + " to " + rest
}

// read records stats, of the run's read of its files, as the read returns.
func (s *readSignals) read(stats *manifest.RestoreStats) {
	s.stats = stats
}

// stopped is whether the signal's cancellation stopped the run's read of
// its files: every file it failed failed with the cancellation, or once it
// came (RestoreStats.Canceled), though the error the run makes of them says so
// only in their reasons. It is judged as the run returns, so a failure
// counted after the read, as download counts a path it didn't find, is one.
// #2646 review: it was whether the context was cancelled when the read
// returned, so a read that failed on its own, as a checksum mismatch, with a
// signal just after, exited 130 or 143, and its error read as an
// interruption, to finish with a rerun that keeps the files there.
func (s *readSignals) stopped() bool {
	return s.stats != nil && s.stats.Failed > 0 && s.stats.Canceled == s.stats.Failed
}

// failedNothingOfItsOwn is whether the run's read of its files, if it ran,
// failed no file but for the cancellation: then an error the run returned
// that wraps the cancellation is the signal's (stoppedBySignal). The #2646
// review's third round, item 4: it was the signal's whatever the read
// showed, so a restore with a checksum failure before the signal, whose
// later call took the cancelled context (storage.Err(), download's
// readRefusal), exited 130.
func (s *readSignals) failedNothingOfItsOwn() bool {
	return s.stats == nil || s.stats.Canceled == s.stats.Failed
}

// outcome stops catching the signals and returns the run's error, err: a
// *readInterruptedError when the signal stopped the run (interrupts). A
// signal that arrived too late to stop it, or as it failed on its own, is
// said on w (#2038 review), and err is returned as it is.
func (s *readSignals) outcome(w io.Writer, err error) error {
	s.stop()
	sig := s.caught()
	switch {
	case sig == nil:
		return err
	case err != nil && s.interrupts(sig, err):
		return &readInterruptedError{InterruptedError: &InterruptedError{Signal: sig}, signals: s, cause: err}
	case err == nil || errors.Is(err, ErrPending):
		_, _ = fmt.Fprintf(w, "⚠️  %s arrived as the %s finished, too late to stop it; what it reported stands\n",
			signalName(sig), s.verb)
	default:
		warnSignalOnFailure(w, sig, "the "+s.verb)
		// The read's stats are its outcome's, and none came with an error
		// (manifest.SelectiveExtractor.BatchRestore): a job's download
		// keeps its job ready by the same count, so again is true of it.
		if s.stats != nil && s.stats.Canceled > 0 && !s.temp {
			_, _ = fmt.Fprintf(w, "⚠️  %d of the %d file(s) it failed were stopped by %s, and their temporary files "+
				"removed; the %d file(s) it %s to %s are kept. Once the other failures are dealt with, %s\n",
				s.stats.Canceled, s.stats.Failed, signalName(sig), s.stats.Restored, s.done, s.dir, s.again)
		}
	}
	return err
}

// interrupts is whether err, the run's error, is the signal's, sig, for
// the interruption to replace: the read's outcome error (readOutcome), or
// one that wraps it to say how the run is retried, when the signal stopped
// the read (stopped), or an error that wraps the cancellation when the read
// failed nothing of its own (failedNothingOfItsOwn). An error that holds a
// failure of the run's own never is, whatever the read showed
// (manifest.IsOwnFailure), nor the outcome of a read that failed files
// --skip-existing kept that had gone (keptGoneRetry). The #2646 review's
// fifth round, item 4: any error was the signal's once it stopped the read,
// so the guard's refusal after it, of a manifest downgrade or the data
// stored over, or those files gone, exited 130 or 143, the refusal only in
// the cause. The #2683 review's sixth round, item 4: the outcome was the
// signal's only bare, so a job's download the signal stopped as it judged
// its objects, whose outcome says the job stays ready, exited 1.
func (s *readSignals) interrupts(sig os.Signal, err error) bool {
	if manifest.IsOwnFailure(err) {
		return false
	}
	var outcome *readOutcome
	if errors.As(err, &outcome) && s.stopped() && s.stats.KeptGone == 0 {
		return true
	}
	return s.failedNothingOfItsOwn() && stoppedBySignal(sig, err)
}

// readInterruptedError is a restore or a download that SIGINT or SIGTERM
// stopped (#2619). It unwraps to the *InterruptedError, so it exits 130 or
// 143, and to cause, the run's own error.
type readInterruptedError struct {
	*InterruptedError
	signals *readSignals
	cause   error
}

// Error names the signal, what the run kept and removed, and how to finish
// it.
func (e *readInterruptedError) Error() string {
	s, name := e.signals, signalName(e.Signal)
	rerun := s.rerun
	if rerun == "" {
		rerun = "run the same command again"
	}
	switch {
	case s.temp:
		return fmt.Sprintf("%s interrupted by %s, and the temporary directory it read the file into is removed; %s: %v",
			s.verb, name, rerun, e.cause)
	case s.stats == nil:
		return fmt.Sprintf("%s interrupted by %s before it %s a file; %s: %v", s.verb, name, s.done, rerun, e.cause)
	case s.stats.Restored == 0:
		return fmt.Sprintf("%s interrupted by %s before it %s a file to %s, and the temporary files of those it "+
			"was writing are removed (a failure below names any it couldn't remove); %s: %v",
			s.verb, name, s.done, s.dir, rerun, e.cause)
	}
	return fmt.Sprintf("%s interrupted by %s: the %d file(s) it %s to %s are kept, and the temporary files of "+
		"those it was still writing are removed (a failure below names any it couldn't remove); %s: %v",
		s.verb, name, s.stats.Restored, s.done, s.dir, s.again, e.cause)
}

// Unwrap is the *InterruptedError, for the exit code, and the run's error.
func (e *readInterruptedError) Unwrap() []error { return []error{e.InterruptedError, e.cause} }

// downloadOutcomeError is restoreOutcomeError for download, whose error said
// "restore failed" (#2047).
func downloadOutcomeError(stats *manifest.RestoreStats) error {
	return readOutcomeError(stats, "download", "downloaded")
}

// readOutcome is readOutcomeError's error, which a signal that stopped the
// read replaces (readSignals.interrupts).
type readOutcome struct{ error }

// Unwrap returns the error.
func (e *readOutcome) Unwrap() error { return e.error }

// readOutcomeError is the outcome error of a command that reads files out of
// an upload: what is the command's verb ("restore"), and done says what a
// file it read is ("restored").
func readOutcomeError(stats *manifest.RestoreStats, what, done string) error {
	if stats.Failed == 0 {
		return nil
	}
	var err error
	if stats.Restored == 0 {
		err = fmt.Errorf("%s failed: 0 of %d file(s) %s", what, stats.Failed, done)
	} else {
		err = fmt.Errorf("%s incomplete: %d of %d file(s) failed",
			what, stats.Failed, stats.Restored+stats.Failed)
	}
	// #905: say why. The counts alone left a failed restore undiagnosable.
	if len(stats.Errors) > 0 {
		reasons := stats.Errors[:min(len(stats.Errors), outcomeReasons)]
		// #2108 review: every failed file the reasons listed don't fail,
		// not only the reasons kept past them, at most 15.
		more := ""
		if n := stats.FailedUnnamed(len(reasons)); n > 0 {
			more = fmt.Sprintf("\n  ... and %d more failed file(s)", n)
		}
		err = fmt.Errorf("%w:\n  %s%s", err, strings.Join(reasons, "\n  "), more)
	}
	return &readOutcome{err}
}

// outcomeReasons is how many reasons a restore's error lists
// (readOutcomeError); it counts the files the rest fail.
const outcomeReasons = 5

// errNoRestoreMode is restore's error when no mode is given.
var errNoRestoreMode = fmt.Errorf("%w: specify one of --all, --hash, --file, --git-commit or --dvc-stage", ErrUsage)

// checkEmptyRestoreModes refuses a restore mode that was given and selects
// by nothing (#3027, as #2891 refused download's). `--file ""` was taken for
// a path, so the restore created its output directory, matched no file, and
// exited 1. An empty --hash, --git-commit or --dvc-stage was read as none
// given, so beside another mode it was ignored without a word.
func checkEmptyRestoreModes(cmd *cobra.Command, filePaths []string) error {
	for _, p := range filePaths {
		if p == "" {
			return fmt.Errorf("%w: --file is empty; give the path of a file to restore: the recorded path, a unique "+
				"path suffix, or a unique file name", ErrUsage)
		}
	}
	for _, name := range []string{"hash", "git-commit", "dvc-stage"} {
		if f := cmd.Flags().Lookup(name); f != nil && f.Changed && f.Value.String() == "" {
			return fmt.Errorf("%w: --%s is empty; give its value, or leave --%s off", ErrUsage, name, name)
		}
	}
	return nil
}

// oneRestoreMode accepts exactly one restore mode: --all, --hash, --file
// (repeatable), --git-commit or --dvc-stage (#1254). The run takes the first
// mode set, so a second one used to be ignored without a word.
func oneRestoreMode(all bool, hash string, files []string, gitCommit, dvcStage string) error {
	var set []string
	for _, m := range []struct {
		name string
		on   bool
	}{
		{"--all", all}, {"--hash", hash != ""}, {"--file", len(files) > 0},
		{"--git-commit", gitCommit != ""}, {"--dvc-stage", dvcStage != ""},
	} {
		if m.on {
			set = append(set, m.name)
		}
	}
	switch len(set) {
	case 0:
		return errNoRestoreMode
	case 1:
		return nil
	}
	return fmt.Errorf("%w: %s can't be combined: pick one restore mode", ErrUsage, strings.Join(set, " and "))
}
