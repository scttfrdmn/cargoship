package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// NewDownloadCmd creates the 'download' command for selective extraction
func NewDownloadCmd() *cobra.Command {
	var (
		pattern  string
		files    []string
		shardIDs []int
		region   string
		verbose  bool
		dryRun   bool
		workers  int
		noVerify bool
		flatten  bool
		existing existingFileFlags // #915

		allowRelocated bool         // #1426
		trustPlaintext bool         // #1581
		trustKeys      manifestKeys // #2300
		allowMixed     bool         // #1713 review
	)

	cmd := &cobra.Command{
		Use:   "download S3_URL [OUTPUT_DIR]",
		Short: "Download and extract files from a CargoShip upload",
		Long: `Download and selectively extract files from a CargoShip upload using the manifest.

The download command provides efficient selective extraction by:
1. Downloading the manifest first (it lists files and chunks, not data)
2. Identifying which chunks contain the requested files
3. Only downloading and extracting necessary chunks (10x faster than full download)

Selective extraction options (give one; none downloads every file):
  --pattern    : Glob pattern, matched against the path relative to the
                 uploaded directory, the full path, or the file name
                 (e.g., "*.log", "data/*.csv")
  --files      : Comma-separated file paths, matched as restore --file matches:
                 the recorded path, a unique path suffix, or a unique file name
  --shard-ids  : Only download the files in these shards, numbered from 0 to
                 the upload's shard count minus 1 ('info --verbose' lists them)

One given empty (--files "", --pattern "", or an empty path in --files) is a
usage error, not a download of every file.

A --files path that matches no file gets a warning, and the other files are
downloaded. The download then counts it as a failed file and exits 1, as
restore --file does.

A plaintext manifest beside data stored under a KMS key must itself be stored
under that key, as CargoShip has stored it since v0.44.0. One stored without it
may have replaced an encrypted manifest (--encrypt-manifest), so download
refuses it and writes nothing from it; --trust-plaintext-manifest accepts one
you know is genuine. One written before v0.44.0 gets a warning.

A version whose files don't share one source root (a chain uploaded from
different directories, or such a chain a prune compacted) gets a warning. A
download that would write a file outside the version's source root is
refused, as restore is, with no selector or with one (--pattern '*' selects
every file): such a file may be one a newer version replaced, and it would be
written under its whole path. A selection under the root gets the warning
only. --allow-mixed-roots downloads them anyway.

Examples:
  # Download all files from an upload
  cargoship download s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./restored

  # Download files matching a pattern
  cargoship download s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./logs \
    --pattern "*.log"

  # Download specific files
  cargoship download s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./reports \
    --files "data/report.csv,data/summary.csv"

  # Download specific shards only
  cargoship download s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./restored \
    --shard-ids 0,2,4

  # Dry run to see what would be downloaded
  cargoship download s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./restored \
    --pattern "*.csv" --dry-run
`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			// #2619: SIGINT and SIGTERM stop the download, as they stop restore.
			ctx, signals := catchReadSignals("download", "downloaded")
			defer func() { err = signals.outcome(cmd.ErrOrStderr(), err) }()
			if workers < 1 {
				return fmt.Errorf("%w: --workers must be at least 1 (got %d)", ErrUsage, workers)
			}
			if err := checkEmptySelectors(cmd, files, pattern); err != nil {
				return err
			}
			// #1461: each of these selects the files, and the first one set won,
			// so `--files a --pattern '*.log'` downloaded a and ignored the pattern.
			var selectors []string
			for name, set := range map[string]bool{"--files": len(files) > 0, "--pattern": pattern != "", "--shard-ids": len(shardIDs) > 0} {
				if set {
					selectors = append(selectors, name)
				}
			}
			if len(selectors) > 1 {
				sort.Strings(selectors)
				return fmt.Errorf("%w: %s each select the files to download; give one", ErrUsage, strings.Join(selectors, " and "))
			}
			// #1433: a malformed pattern matched nothing.
			if err := manifest.ValidatePattern(pattern); err != nil {
				return fmt.Errorf("%w: --pattern: %v", ErrUsage, err)
			}
			// #1760: a shard the upload doesn't have selected nothing, and
			// the rest were downloaded. One under 0 can't be any upload's;
			// the rest are checked against the manifest.
			for _, id := range shardIDs {
				if id < 0 {
					return fmt.Errorf("%w: --shard-ids must be 0 or more, got %d", ErrUsage, id)
				}
			}

			// #1238: the upload's URL, parsed as info parses it.
			bucket, actualPrefix, uploadID, err := parseUploadURL(args[0])
			if err != nil {
				return err
			}

			// Get output directory (optional for dry-run)
			var outputDir string
			if len(args) >= 2 {
				outputDir = args[1]
			}
			if outputDir == "" && !dryRun {
				return fmt.Errorf("%w: OUTPUT_DIR is required (unless --dry-run is specified)", ErrUsage)
			}
			signals.at(outputDir, &existing)

			// Load AWS config
			cfg, err := loadAWSConfig(ctx, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}

			s3Client := newS3Client(cfg)

			// Create KMS client for encrypted manifest support (Issue #163)
			kmsClient := newKMSClient(cfg, s3Client, bucket)

			// Step 1: Encrypted or plain, and for an incremental version the whole
			// dataset rather than that version's delta (#975).
			m, es, err := loadEffectiveManifest(ctx, s3Client, kmsClient, bucket, actualPrefix, uploadID, allowRelocated)
			if err != nil {
				return err
			}
			// One extractor selects and downloads. Both storage layouts go
			// through it: `download` used to carry its own tar loop for the
			// chunked case, which joined the untrusted tar header name onto the
			// output directory with no containment check (a live copy of the
			// #282 path traversal) and, never routed through the shared code,
			// also missed verify-on-restore (#283) and the dataset-relative
			// layout (#287). One extraction path, one sanitizer. (#311)
			// #1581: as restore (#1560), a read of data whose plaintext
			// manifest isn't stored under the data's KMS key fails; #1615: and
			// so does one through a plaintext manifest of its chain.
			storage := es.readGuard(s3Client, kmsClient, bucket, actualPrefix, uploadID, trustPlaintext, trustKeys)
			extractor := oneCallExtractor(m, storage).
				SetBucket(bucket).       // where the manifest actually came from (#335)
				SetPrefix(actualPrefix). // and the prefix it came from (#1032)
				SetVerify(!noVerify).
				SetFlatten(flatten).
				SetExisting(existing.policy()).
				SetNewestNameWins(existing.newestNameWins). // #1433
				SetKeepCopies(existing.keepCopies).         // #1972
				SetConcurrency(workers)                     // #1173: --workers was accepted and never read

			// Step 2: Determine which files to download based on filters
			query := manifest.NewManifestQuery(m)
			var filesToDownload []manifest.FileEntry
			// #1886 review round 3: the files are restored by the paths
			// they record, so the restore can't say which file it took a `\`
			// target for, as restore --file does. It is said here.
			var slashed []string
			// missing are the --files paths no file in the manifest matched.
			var missing []string

			if len(files) > 0 {
				// #1250: matched as restore --file matches, not by exact path.
				selected, notFound, err := selectFilesByPath(extractor, files)
				if err != nil {
					return err
				}
				missing = notFound
				slashed = extractor.SlashedTargets(files, outputDir)
				for _, p := range missing {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  Warning: file not found in manifest: %s\n", p) // #2320: not a result
				}
				// #983: a selection that selects nothing is a failure, not an
				// empty success a script can't tell from a real download.
				if len(selected) == 0 {
					return fmt.Errorf("none of the requested --files are in the manifest: %s", strings.Join(missing, ", "))
				}
				filesToDownload = selected
			} else if pattern != "" {
				// Download files matching pattern
				filesToDownload = query.ListFiles(pattern)
			} else if len(shardIDs) > 0 {
				// Download all files from specific shards. #1760: one the upload
				// doesn't have selected nothing, and the rest were downloaded.
				for _, shardID := range shardIDs {
					shardFiles := query.FilesInShard(shardID)
					if shardID >= m.ShardCount && len(shardFiles) == 0 {
						return fmt.Errorf("%w: --shard-ids %d: the upload has %s ('info --verbose' lists them)", ErrUsage, shardID, shardsOf(m.ShardCount))
					}
					filesToDownload = append(filesToDownload, shardFiles...)
				}
			} else {
				// Download all files
				filesToDownload = query.ListFiles("")
			}

			if len(filesToDownload) == 0 {
				if pattern != "" || len(shardIDs) > 0 {
					return fmt.Errorf("no files matched the selection criteria (--pattern/--shard-ids)")
				}
				termsafe.Println("⚠️  The manifest records no files")
				return nil
			}
			// #1713 review: as restore --all refuses a version whose files
			// don't share one root, by the files selected (#1735 review), not
			// by whether a selector was given: --pattern '*' selects them all.
			// A selection under the version's root gets the warning above.
			if sel := manifest.SelectionOutsideRoot(m, filesToDownload); sel.Files > 0 && !allowMixed {
				return es.mixedRoots.outsideRefusal("download", uploadID, "the files selected", sel,
					"re-run with --allow-mixed-roots to download them anyway, or select only files under "+sel.SourcePath)
			}

			// Calculate total size
			var totalSize int64
			for _, file := range filesToDownload {
				totalSize += file.Size
			}

			termsafe.Printf("📦 Selected %d files (%s uncompressed)\n\n",
				len(filesToDownload), humanize.Bytes(uint64(totalSize)))
			// #983: --verbose was accepted and never read.
			if verbose && !dryRun {
				printDownloadList(termsafe.Stdout(), "   ", filesToDownload)
				termsafe.Println()
			}

			// Step 3: Report the chunk fan-in, and for a dry run stop here.
			// Chunks pack many files per S3 object, so the interesting number is
			// how many objects have to be fetched; a direct-upload file is its
			// own object. Decided per file, as the extractor does: an
			// incremental chain can mix both kinds (#1106).
			chunkFiles, directFiles := splitByStorage(m, filesToDownload)
			if len(chunkFiles) > 0 {
				termsafe.Printf("🎯 Need to download %d chunks (out of %d total)\n\n", len(chunkFiles), m.TotalChunks)
			}
			targets := make([]string, len(filesToDownload))
			for i, file := range filesToDownload {
				targets[i] = file.Path
			}
			// #2689 review round 2: as restore refuses it, before it reads
			// anything, a file of a compacted version's root whose read
			// couldn't tell it is the dataset's, naming the listing and the
			// permission it needs.
			if err := extractor.CompactedRootErr(targets); err != nil {
				return fmt.Errorf("download refused: %w (nothing was read)", err)
			}
			// #2017 review round 2: as restore decides them, the copies are
			// decided before anything is written, and a dry run says how.
			copies, err := planCopies(extractor, targets)
			if err != nil {
				return err
			}
			if dryRun {
				printSlashed(cmd.ErrOrStderr(), "Would download", slashed)
				copies.print(cmd.ErrOrStderr())
				printDownloadPlan(m, bucket, chunkFiles, directFiles)
				termsafe.Printf("\nTotal: %d files, %s\n", len(filesToDownload), humanize.Bytes(uint64(totalSize)))
				// #2617: and exits 1 with the refusal of its reads, as the
				// download does: of the objects it would read, by their
				// HEADs, which leave out those of files --skip-existing keeps
				// (the #2634 review). One that reads nothing refuses none.
				report, err := dryRunObjects(ctx, chunkRestorer(s3Client, 0, extractor, storage), bucket, extractor,
					targets, outputDir)
				if err != nil {
					return fmt.Errorf("dry run: %w", err)
				}
				if len(report.Objects) == 0 && len(report.Refused) == 0 {
					return nil
				}
				return dryRunExit(dryRunReadRefusal(ctx, termsafe.Stdout(), storage, "download", report.Objects, report.Refused))
			}
			if copies.refusal != nil {
				return copies.refusal
			}

			// Step 4: Create output directory
			if err := os.MkdirAll(outputDir, 0755); err != nil {
				return fmt.Errorf("failed to create output directory: %w", err)
			}

			// Step 5: Download and extract through the shared SelectiveExtractor.
			startTime := time.Now()
			stats, err := extractor.BatchRestore(ctx, targets, outputDir)
			signals.read(stats)
			if err != nil {
				return fmt.Errorf("failed to download files: %w", err)
			}
			countMissing(stats, missing) // #2210
			printSlashed(cmd.ErrOrStderr(), "Downloaded", slashed)
			printCopies(cmd.ErrOrStderr(), stats)
			if err := readRefusal(termsafe.Stdout(), storage, "download", stats.Restored, outputDir); err != nil {
				return err
			}

			duration := time.Since(startTime)
			throughput := float64(stats.Bytes) / duration.Seconds() / 1024 / 1024 // MB/s

			// #905: no success banner over a partial or failed download.
			switch {
			case stats.Failed == 0:
				termsafe.Printf("✅ Download complete!\n")
			case stats.Restored == 0:
				termsafe.Printf("❌ Download failed: no files were extracted\n")
			default:
				termsafe.Printf("⚠️  Download incomplete: %d of %d file(s) failed\n", stats.Failed, stats.Restored+stats.Failed)
			}
			termsafe.Printf("   Files extracted: %d files\n", stats.Restored)
			if stats.Skipped > 0 {
				termsafe.Printf("   Kept (existing): %d files\n", stats.Skipped)
			}
			termsafe.Print(downloadedLine(m, stats.ChunksDownloaded)) // #1310
			termsafe.Printf("   Data size: %s\n", humanize.Bytes(uint64(stats.Bytes)))
			termsafe.Printf("   Duration: %s\n", duration.Round(time.Millisecond))
			termsafe.Printf("   Throughput: %.2f MB/s\n", throughput)
			termsafe.Printf("   Output directory: %s\n", outputDir)
			// The error below names the first few reasons; --verbose lists every
			// one recorded.
			if verbose && len(stats.Errors) > 0 {
				_, _ = fmt.Fprintln(termsafe.Stderr(), "Failures:")
				for _, reason := range stats.Errors {
					_, _ = fmt.Fprintf(termsafe.Stderr(), "   %s\n", reason)
				}
			}

			return downloadOutcomeError(stats)
		},
	}

	cmd.Flags().StringVar(&pattern, "pattern", "", patternFlagUsage)
	cmd.Flags().StringSliceVar(&files, "files", nil, "Comma-separated file paths to download: the recorded path, a unique path suffix, or a unique file name (as restore --file)")
	cmd.Flags().IntSliceVar(&shardIDs, "shard-ids", nil, "Comma-separated shard IDs to download, from 0 to the upload's shard count minus 1 ('info --verbose' lists them)")
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "List each selected file before downloading, and every recorded failure after")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be downloaded without actually downloading")
	cmd.Flags().IntVar(&workers, "workers", manifest.DefaultRestoreConcurrency,
		"Chunks (or direct-mode objects) to download and extract in parallel")
	cmd.Flags().BoolVar(&noVerify, "no-verify", false, "Skip restore-time checksum verification (faster, but won't detect corrupted stored data)")
	cmd.Flags().BoolVar(&flatten, "flatten", false, "Write downloaded files by basename into the output dir instead of recreating their directory structure")
	existing.add(cmd)
	addAllowRelocatedFlag(cmd, &allowRelocated)
	addTrustPlaintextManifestFlag(cmd, &trustPlaintext)
	addTrustManifestKeyFlag(cmd, &trustKeys)
	addAllowMixedRootsFlag(cmd, &allowMixed, "Download files of") // #1713 review; a selection too (#1735, #1785)

	return cmd
}

// errNoBucket is the parse error of an s3:// URL that names no bucket.
var errNoBucket = errors.New("URL names no bucket: want s3://BUCKET[/PREFIX]")

// parseS3URL parses s3://bucket/prefix/uploads/upload-id format
func parseS3URL(s3URL string) (bucket, prefix string, err error) {
	if len(s3URL) < 5 || s3URL[:5] != "s3://" {
		return "", "", fmt.Errorf("URL must start with s3://")
	}

	// Remove s3:// prefix
	path := s3URL[5:]

	// Find first slash
	slashIdx := -1
	for i, c := range path {
		if c == '/' {
			slashIdx = i
			break
		}
	}

	if slashIdx == -1 {
		slashIdx = len(path) // no slash: just a bucket
	}
	bucket = path[:slashIdx]
	if bucket == "" {
		// #1309: s3:// and s3:///p name no bucket; they reached S3 as a
		// request with an empty bucket name.
		return "", "", errNoBucket
	}
	if slashIdx < len(path) {
		prefix = path[slashIdx+1:]
	}

	// #1118: one prefix form, as parseS3Destination returns (#1012). "s3://b//p"
	// reached the readers and writers as "/p", a different S3 key prefix.
	return bucket, manifest.NormalizePrefix(prefix), nil
}

// checkEmptySelectors refuses a --files or --pattern that was given and
// selects by nothing (#2891). pflag reads `--files ""` as no paths, and an
// empty selector read as none downloaded the whole upload, exit 0, so a
// script's `--files "$LIST"` with LIST empty paid the egress of every file.
// An empty path in --files (`--files "a.txt,"`) can name no file either.
// --shard-ids needs no check: pflag refuses `--shard-ids ""` as no integer.
func checkEmptySelectors(cmd *cobra.Command, files []string, pattern string) error {
	if cmd.Flags().Changed("files") {
		if len(files) == 0 {
			return fmt.Errorf("%w: --files is empty; give the paths to download, or leave --files off to download every file", ErrUsage)
		}
		for _, p := range files {
			if p == "" {
				return fmt.Errorf("%w: --files names an empty path (%q); each comma-separated path must name a file", ErrUsage, strings.Join(files, ","))
			}
		}
	}
	if cmd.Flags().Changed("pattern") && pattern == "" {
		return fmt.Errorf("%w: --pattern is empty; give a pattern, or leave --pattern off to download every file", ErrUsage)
	}
	return nil
}

// shardsOf names an upload's n shards for a refusal: "shards 0 to 7".
func shardsOf(n int) string {
	switch n {
	case 0:
		return "no shard count"
	case 1:
		return "one shard, 0"
	}
	return fmt.Sprintf("shards 0 to %d", n-1)
}

// countMissing counts each --files path that matched no file as a file of
// the download that failed, with the reason BatchRestore gives restore --file
// for one (#2210). The download warned of them, then said "Download
// complete!" and exited 0.
func countMissing(stats *manifest.RestoreStats, missing []string) {
	for _, p := range missing {
		stats.Failed++
		stats.Errors = append(stats.Errors, p+": not found in manifest")
	}
}

// selectFilesByPath resolves each --files path by the rule restore --file
// uses (#1250): the recorded path, a unique path suffix, or a unique file name.
// download used to accept only the exact recorded path, which is the uploading
// host's absolute path, so the relative form its own help showed matched
// nothing. A path that matches several files refuses the whole selection, as
// restore does (#921), so nothing is downloaded for an ambiguous name. Paths
// that match nothing are returned in missing. Two paths naming one file select
// it once.
func selectFilesByPath(se *manifest.SelectiveExtractor, paths []string) (selected []manifest.FileEntry, missing []string, err error) {
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		entry, rerr := se.ResolveFile(p)
		if rerr != nil {
			return nil, nil, fmt.Errorf("--files %w", rerr)
		}
		if entry == nil {
			missing = append(missing, p)
			continue
		}
		if !seen[entry.Path] {
			seen[entry.Path] = true
			selected = append(selected, *entry)
		}
	}
	return selected, missing, nil
}

// splitByStorage splits files into those packed in one of m's chunks, grouped
// by chunk S3Key, and direct-upload files stored as objects of their own (a
// file whose S3Key is no chunk's, #1106). Grouped by S3Key, not chunk ID: IDs
// repeat across the versions of an incremental chain's effective manifest
// (#554), which download reads (#975).
func splitByStorage(m *manifest.Manifest, files []manifest.FileEntry) (chunkFiles map[string][]manifest.FileEntry, direct []manifest.FileEntry) {
	chunkKeys := make(map[string]bool, len(m.Chunks))
	for i := range m.Chunks {
		chunkKeys[m.Chunks[i].S3Key] = true
	}
	chunkFiles = make(map[string][]manifest.FileEntry)
	for _, f := range files {
		if chunkKeys[f.S3Key] {
			chunkFiles[f.S3Key] = append(chunkFiles[f.S3Key], f)
		} else {
			direct = append(direct, f)
		}
	}
	return chunkFiles, direct
}

// printDownloadPlan prints what a download would fetch: each chunk with its
// files, then the direct-upload objects. Each key and path is on its row
// (#3008).
func printDownloadPlan(m *manifest.Manifest, bucket string, chunkFiles map[string][]manifest.FileEntry, direct []manifest.FileEntry) {
	w := termsafe.Stdout()
	if len(chunkFiles) > 0 {
		termsafe.Println("🔍 Dry run - would download:")
		printed := make(map[string]bool, len(chunkFiles))
		for i := range m.Chunks {
			chunk := &m.Chunks[i]
			files, ok := chunkFiles[chunk.S3Key]
			if !ok || printed[chunk.S3Key] {
				continue
			}
			printed[chunk.S3Key] = true
			termsafe.Printf("\n  Chunk %d (s3://%s/%s, %s compressed):\n",
				chunk.ID, bucket, termsafe.LineFor(w, chunk.S3Key), humanize.Bytes(uint64(chunk.CompressedSize)))
			printDownloadList(w, "    - ", files)
		}
	}
	if len(direct) > 0 {
		termsafe.Println("🔍 Dry run - would download (direct-upload objects):")
		printDownloadList(w, "    - ", direct)
	}
}

// printDownloadList prints to w each file's path and size, on a row of its
// own that starts with indent (#3008).
func printDownloadList(w io.Writer, indent string, files []manifest.FileEntry) {
	for _, file := range files {
		_, _ = fmt.Fprintf(w, "%s%s (%s)\n", indent, termsafe.LineFor(w, file.Path), humanize.Bytes(uint64(file.Size)))
	}
}
