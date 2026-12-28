package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// NewInfoCmd creates the 'info' command for displaying upload metadata
func NewInfoCmd() *cobra.Command {
	var (
		bucket   string
		prefix   string
		uploadID string
		region   string
		verbose  bool
		json     bool

		allowRelocated bool         // #1426
		trustKeys      manifestKeys // #2300
	)

	cmd := &cobra.Command{
		Use:   "info [s3://bucket/prefix/uploads/upload-id]",
		Short: "Display metadata and statistics for a CargoShip upload",
		Args:  cobra.MaximumNArgs(1),
		Long: `Display comprehensive metadata for a CargoShip upload without downloading data.

The info command downloads only the upload's manifest, none of its data, and displays:
- Upload identification (ID, timestamp, source)
- File statistics (count, size, compression ratio)
- Shard distribution (per-shard statistics)
- Compression settings (algorithm, level, ratio achieved)
- Storage location (bucket, prefix, region)

A direct upload stores each file as its own object, not compressed, so for one
info shows the stored size and object count in place of the compression and
shard statistics.

This is useful for:
- Inspecting upload metadata before downloading
- Verifying upload completed successfully
- Planning selective extractions
- Auditing archived datasets

Examples:
  # Using S3 URL (Issue #98)
  cargoship info s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718

  # Using flags (backward compatibility)
  cargoship info --bucket my-bucket --prefix cargoship --upload-id 20261201-a1b2c3d4e5f60718

  # Show detailed per-shard statistics
  cargoship info s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --verbose

  # Output as JSON for scripting
  cargoship info s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --json
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			// Parse S3 URL from positional argument if provided (Issue #98)
			if err := resolveUploadTarget(args, &bucket, &prefix, &uploadID); err != nil {
				return err
			}

			// Load AWS config
			cfg, err := loadAWSConfig(ctx, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}

			s3Client := newS3Client(cfg)

			// Create KMS client for encrypted manifest support (Issue #163)
			kmsClient := newKMSClient(cfg, s3Client, bucket)

			// Download manifest from S3 (supports both encrypted and regular manifests)
			if !json {
				termsafe.Printf("📥 Loading manifest: s3://%s/%s/uploads/%s/\n\n", bucket, prefix, uploadID)
			}

			// #1433: an incremental version's own manifest is its delta, so
			// info reported the files it changed as the dataset's. The chain
			// is resolved for the whole dataset as of this version; the rest of
			// the report is the version's own, and says so. --json prints the
			// version's manifest as stored, as it always has. #1827: it resolves
			// the chain too, for the warning about its source roots.
			eff, es, err := resolveEffectiveManifest(ctx, s3Client, kmsClient, bucket, prefix, uploadID, allowRelocated)
			if es.own == nil {
				// The version's own manifest couldn't be read. #1863 review
				// round 2: --json says so as it did before it resolved the
				// chain; err is resolveEffectiveManifest's "failed to load
				// manifest" around the download's error.
				if json {
					if inner := errors.Unwrap(err); inner != nil {
						err = inner
					}
					return manifestReadError(err) // #2392: once
				}
				return err
			}
			// The version was read; a chain that failed to resolve is
			// reported below, and info then exits non-zero.
			m, src, chainErr := es.own, es.form, err
			// #2300: as list warns, on stderr, of a chain whose encrypted
			// manifests aren't sealed under one key.
			notes, kerr := manifest.CheckManifestKeys(ctx, s3Client, es.chain, trustKeys)
			warnManifestKeys(cmd.ErrOrStderr(), notes, kerr)
			// #1426: on stderr with --json, whose stdout is the manifest alone.
			if note := relocatedNote(uploadID, src.RelocatedFrom) + rootedNote(uploadID, src); json {
				_, _ = fmt.Fprint(termsafe.Stderr(), note)
				// #1827: as info and list --json say it (#1713). A chain that
				// can't be resolved doesn't fail --json, which prints the
				// version's own manifest, as before.
				_, _ = fmt.Fprint(termsafe.Stderr(), es.mixedRoots.warning(termsafe.Stderr(), uploadID))
				if chainErr != nil {
					_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  %v, so whether its versions share one source root isn't checked\n", chainErr)
				}
			} else {
				termsafe.Print(note)
				// #1713: a chain of two source roots, as list and restore say.
				termsafe.Print(es.mixedRoots.warning(termsafe.Stdout(), uploadID))
			}

			// JSON output for scripting
			if json {
				jsonData, err := m.ToJSON()
				if err != nil {
					return fmt.Errorf("failed to serialize manifest as JSON: %w", err)
				}
				// #1827: and the warning's mixed_source_roots, as list --json has
				// it, after the manifest's own members; left out when its files
				// share one root.
				if mr := es.mixedRoots.asJSON(); mr != nil {
					if jsonData, err = withJSONField(jsonData, "mixed_source_roots", mr); err != nil {
						return fmt.Errorf("failed to serialize manifest as JSON: %w", err)
					}
				}
				// #1863 review round 2: a chain that couldn't be resolved isn't
				// one root, so the document says the roots aren't known rather
				// than leave the field out.
				if chainErr != nil {
					if jsonData, err = withJSONField(jsonData, "mixed_source_roots_unknown", true); err != nil {
						return fmt.Errorf("failed to serialize manifest as JSON: %w", err)
					}
				}
				termsafe.Println(string(jsonData))
				return nil
			}

			// Display upload metadata. #2879: a name or key the manifest
			// records is shown on its row, on a terminal.
			row := func(s string) string { return termsafe.LineFor(termsafe.Stdout(), s) }
			_, _ = fmt.Fprintf(rawStdout(), "📦 %s\n", makeHeader("Upload Information"))
			termsafe.Printf("   Upload ID:        %s\n", m.UploadID)
			termsafe.Printf("   Created:          %s (%s)\n", // #1254: humanize.Time says "ago"
				m.CreatedAt.Format(time.RFC3339),
				humanize.Time(m.CreatedAt))

			if !m.CompletedAt.IsZero() {
				duration := m.CompletedAt.Sub(m.CreatedAt)
				termsafe.Printf("   Completed:        %s (took %s)\n",
					m.CompletedAt.Format(time.RFC3339),
					duration.Round(time.Second))
			}

			termsafe.Printf("   Source:           %s\n", row(m.SourcePath))
			termsafe.Printf("   Hostname:         %s\n", row(m.Hostname))
			termsafe.Printf("   Manifest Version: %s\n", m.Version)
			termsafe.Printf("   Manifest Form:    %s\n", src) // #1039
			if len(m.FormatFeatures) > 0 {
				termsafe.Printf("   Format Features:  %s\n", strings.Join(m.FormatFeatures, ", "))
			}
			termsafe.Println()

			// Storage location
			_, _ = fmt.Fprintf(rawStdout(), "📍 %s\n", makeHeader("Storage Location"))
			termsafe.Printf("   Bucket:           %s\n", row(m.Bucket))
			termsafe.Printf("   Prefix:           %s\n", row(m.Prefix))
			termsafe.Printf("   Region:           %s\n", row(m.Region))
			termsafe.Printf("   S3 URL:           s3://%s/%s\n", row(m.Bucket), row(m.Prefix))
			termsafe.Println()

			// File statistics
			stats := "Dataset Statistics"
			if m.PreviousManifestID != "" {
				printDatasetVersion(m, eff, chainErr)
				stats = "This Version's Statistics"
			}
			_, _ = fmt.Fprintf(rawStdout(), "📊 %s\n", makeHeader(stats))
			termsafe.Printf("   Total Files:      %s files\n", humanize.Comma(m.TotalFiles))
			if m.IsDirectUpload() {
				printDirectInfo(m)
				return chainErr
			}
			termsafe.Printf("   Total Size:       %s (uncompressed)\n", humanize.Bytes(uint64(m.TotalBytes)))

			// The compressed size of the chunks m names, as list reports it
			// (#2679): a compacted version's shards count its own chunks only.
			totalCompressedSize := compressedSizeOf(m, false)
			termsafe.Printf("   Compressed Size:  %s (%s)\n",
				humanize.Bytes(uint64(totalCompressedSize)), compressionShareText(m))

			// Space savings
			savedBytes := m.TotalBytes - totalCompressedSize
			if savedBytes > 0 {
				savedPercent := (float64(savedBytes) / float64(m.TotalBytes)) * 100
				termsafe.Printf("   Space Saved:      %s (%.1f%% reduction)\n",
					humanize.Bytes(uint64(savedBytes)),
					savedPercent)
			}
			termsafe.Println()

			// Compression settings
			_, _ = fmt.Fprintf(rawStdout(), "🗜️  %s\n", makeHeader("Compression"))
			termsafe.Printf("   Algorithm:        %s\n", m.CompressionType)
			termsafe.Printf("   Level:            %s\n", compressionLevelText(m))
			termsafe.Printf("   Ratio:            %s\n", compressionRatioText(m))
			termsafe.Println()

			// Shard distribution
			_, _ = fmt.Fprintf(rawStdout(), "🎯 %s\n", makeHeader("Shard Distribution"))
			termsafe.Printf("   Total Shards:     %d\n", m.ShardCount)
			termsafe.Printf("   Total Chunks:     %d (%.1f chunks/shard avg)\n",
				m.TotalChunks,
				float64(m.TotalChunks)/float64(m.ShardCount))
			termsafe.Println()

			// Verbose: Per-shard statistics
			if verbose {
				_, _ = fmt.Fprintf(rawStdout(), "📈 %s\n", makeHeader("Per-Shard Statistics"))
				termsafe.Println()

				for _, shard := range m.Shards {
					termsafe.Printf("   Shard %d:\n", shard.ID)
					termsafe.Printf("      Prefix:           %s\n", row(shard.Prefix))
					termsafe.Printf("      Chunks:           %d chunks\n", shard.ChunkCount)
					termsafe.Printf("      Files:            %s files\n", humanize.Comma(shard.FileCount))
					termsafe.Printf("      Uncompressed:     %s\n", humanize.Bytes(uint64(shard.UncompressedSize)))
					termsafe.Printf("      Compressed:       %s\n", humanize.Bytes(uint64(shard.CompressedSize)))

					if shard.UncompressedSize > 0 {
						ratio := float64(shard.CompressedSize) / float64(shard.UncompressedSize)
						termsafe.Printf("      Compression:      %.1f%% of original\n", ratio*100)
					}
					termsafe.Println()
				}
			} else {
				termsafe.Printf("   💡 Use --verbose to see per-shard statistics\n\n")
			}

			// Storage efficiency metrics
			if m.TotalFiles > 0 {
				avgFileSize := m.TotalBytes / m.TotalFiles
				_, _ = fmt.Fprintf(rawStdout(), "💾 %s\n", makeHeader("Storage Efficiency"))
				termsafe.Printf("   Avg File Size:    %s\n", humanize.Bytes(uint64(avgFileSize)))

				if m.TotalChunks > 0 {
					avgChunkSize := totalCompressedSize / int64(m.TotalChunks)
					filesPerChunk := m.TotalFiles / int64(m.TotalChunks)
					termsafe.Printf("   Avg Chunk Size:   %s (compressed)\n", humanize.Bytes(uint64(avgChunkSize)))
					termsafe.Printf("   Files per Chunk:  %d files\n", filesPerChunk)
				}
				termsafe.Println()
			}

			return chainErr
		},
	}

	cmd.Flags().StringVarP(&bucket, "bucket", "b", "", "S3 bucket name (or provide S3 URL as argument)")
	cmd.Flags().StringVarP(&prefix, "prefix", "p", "", "S3 prefix for upload (default: empty)")
	cmd.Flags().StringVarP(&uploadID, "upload-id", "u", "", "Upload ID to inspect (or provide S3 URL as argument)")
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show detailed per-shard statistics")
	cmd.Flags().BoolVar(&json, "json", false, "Output manifest as JSON for scripting")
	addAllowRelocatedFlag(cmd, &allowRelocated)
	addTrustManifestKeyFlag(cmd, &trustKeys)

	return cmd
}

// manifestReadError is err, a failed read of an upload's manifest, as a
// command's error: "failed to download manifest from S3" around it, once
// (#2392). The manifest package's error for a manifest that isn't stored
// already starts so, and info --json, verify and cost upload said it twice,
// and balance's "failed to download manifest" said it again in other words.
func manifestReadError(err error) error {
	if strings.HasPrefix(err.Error(), "failed to download manifest") {
		return err
	}
	return fmt.Errorf("failed to download manifest from S3: %w", err)
}

// printDirectInfo prints the rest of info's report for a direct upload, after
// Total Files (#1310). Its files are stored one object each, as they are, so
// it has no compressed size, compression ratio, shards or chunks to report:
// those said "0 B compressed" and "100.0% reduction".
func printDirectInfo(m *manifest.Manifest) {
	objects, stored := m.DirectObjects()
	termsafe.Printf("   Total Size:       %s\n", humanize.Bytes(uint64(m.TotalBytes)))
	termsafe.Printf("   Storage:          %s\n", manifest.DirectStorageLabel)
	termsafe.Printf("   Stored Size:      %s in %s objects (each file as it is, not compressed)\n",
		humanize.Bytes(uint64(stored)), humanize.Comma(int64(objects)))
	termsafe.Println()

	if m.TotalFiles > 0 {
		_, _ = fmt.Fprintf(rawStdout(), "💾 %s\n", makeHeader("Storage Efficiency"))
		termsafe.Printf("   Avg File Size:    %s\n", humanize.Bytes(uint64(m.TotalBytes/m.TotalFiles)))
		termsafe.Println()
	}
}

// printDatasetVersion prints info's Dataset Version section for m, an
// incremental version (#1433): the version it builds on, the whole dataset as
// of it (eff, or chainErr when the chain couldn't be resolved), and what m
// itself stores. The statistics after it are m's own.
func printDatasetVersion(m, eff *manifest.Manifest, chainErr error) {
	_, _ = fmt.Fprintf(rawStdout(), "🔗 %s\n", makeHeader("Dataset Version"))
	if m.DatasetID != "" {
		termsafe.Printf("   Dataset:          %s\n", m.DatasetID)
	}
	termsafe.Printf("   Version:          %s, builds on %s\n", incrementalLabel(m), m.PreviousManifestID)
	if chainErr != nil {
		termsafe.Printf("   Whole Dataset:    unknown: %v\n", chainErr)
	} else {
		termsafe.Printf("   Whole Dataset:    %s files, %s (as of this version)\n",
			humanize.Comma(eff.TotalFiles), humanize.Bytes(uint64(eff.TotalBytes)))
	}
	termsafe.Printf("   This Version:     %s files, %s, stored by this upload; the rest are read from earlier versions\n",
		humanize.Comma(m.TotalFiles), humanize.Bytes(uint64(m.TotalBytes)))
	termsafe.Println()
}

// makeHeader is title as a section header of info's and cost's output: bold
// on a terminal, and plain text otherwise (#2217), so a file or a pipe gets no
// ANSI escapes. title is made terminal-safe first (#2815), as the bold is
// the CLI's own escape, so a line that holds a header is written to
// rawStdout.
func makeHeader(title string) string {
	return boldHeader(termsafe.String(title), boldHeaders())
}

// boldHeaders reports whether makeHeader bolds: stdout is a terminal and
// NO_COLOR (no-color.org) is unset or empty.
func boldHeaders() bool {
	return os.Getenv("NO_COLOR") == "" && term.IsTerminal(int(os.Stdout.Fd()))
}

// boldHeader is title in ANSI bold when bold is true, else title itself.
func boldHeader(title string, bold bool) string {
	if !bold {
		return title
	}
	return "\033[1m" + title + "\033[0m"
}

// parseUploadPath extracts prefix and upload ID from an S3 path
// Expected formats:
//   - "uploads/upload-id" (no prefix)
//   - "prefix/uploads/upload-id" (with prefix)
//   - "prefix/subdir/uploads/upload-id" (nested prefix)
//
// The split is at the LAST "/uploads/" (#1340). A prefix may have an "uploads"
// segment of its own (team/uploads, allowed since #1012), and an upload ID
// never contains "/", so splitting at the first one read
// "team/uploads/uploads/<id>" as prefix "team" and upload ID "uploads/<id>". A
// trailing slash is dropped; anything after the ID (an object key's path) is
// an error.
func parseUploadPath(path string) (prefix, uploadID string, err error) {
	path = strings.TrimSuffix(path, "/")
	if path == "" {
		return "", "", fmt.Errorf("path cannot be empty")
	}

	const uploadsMarker = "/uploads/"
	switch idx := strings.LastIndex(path, uploadsMarker); {
	case idx >= 0:
		prefix, uploadID = path[:idx], path[idx+len(uploadsMarker):]
	case strings.HasPrefix(path, "uploads/"): // an upload at a bucket root
		uploadID = strings.TrimPrefix(path, "uploads/")
	default:
		return "", "", fmt.Errorf("path must contain '/uploads/' or start with 'uploads/'")
	}

	if uploadID == "" {
		return "", "", fmt.Errorf("upload ID cannot be empty")
	}
	// "uploads" is the marker, never an ID: "team/uploads/uploads/" names no
	// upload, though its trailing slash is gone by now. #2217: it was said to
	// be empty.
	if uploadID == "uploads" {
		return "", "", errors.New(`upload ID "uploads" is reserved: it marks the uploads under a prefix (PREFIX/uploads/<id>), and is never an upload ID`)
	}
	if strings.Contains(uploadID, "/") {
		return "", "", fmt.Errorf("the path must end at the upload ID (prefix/uploads/<id>); %q is not an upload ID", uploadID)
	}
	return prefix, uploadID, nil
}

// resolveUploadTarget fills bucket, prefix and uploadID from the
// s3://bucket/prefix/uploads/<id> URL in args, the form upload prints as its
// next step (#98, #994). A flag given with the URL must agree with it: a flag
// used to win silently, so `delete s3://b/p/uploads/A --upload-id B` deleted B
// (#1340), and a conflict is now a usage error, as it is for upload (#1044).
// With neither the URL nor the flags, or with a malformed URL, it is a usage
// error.
func resolveUploadTarget(args []string, bucket, prefix, uploadID *string) error {
	if len(args) > 0 {
		parsedBucket, parsedPath, err := manifest.ParseS3URL(args[0])
		if err != nil {
			return fmt.Errorf("%w: invalid S3 URL: %w", ErrUsage, err)
		}
		// Expected format: prefix/uploads/upload-id, or uploads/upload-id at
		// the bucket root.
		parsedPrefix, parsedUploadID, err := parseUploadPath(parsedPath)
		if err != nil {
			return fmt.Errorf("%w: invalid upload path in S3 URL: %w", ErrUsage, err)
		}
		for _, f := range []struct {
			flag      string
			value     *string
			fromURL   string
			normalize func(string) string
		}{
			{"--bucket", bucket, parsedBucket, nil},
			{"--prefix", prefix, parsedPrefix, manifest.NormalizePrefix},
			{"--upload-id", uploadID, parsedUploadID, nil},
		} {
			given, want := *f.value, f.fromURL
			if f.normalize != nil {
				given, want = f.normalize(given), f.normalize(want)
			}
			if *f.value != "" && given != want {
				return fmt.Errorf("%w: %s %q disagrees with %s, which names %q; drop the flag, or name the upload by flags alone",
					ErrUsage, f.flag, *f.value, args[0], f.fromURL)
			}
			*f.value = f.fromURL
		}
	}
	if *bucket == "" {
		return fmt.Errorf("%w: bucket is required (give s3://bucket/prefix/uploads/<id> or --bucket)", ErrUsage)
	}
	if *uploadID == "" {
		return fmt.Errorf("%w: upload ID is required (give s3://bucket/prefix/uploads/<id> or --upload-id)", ErrUsage)
	}
	// #1620: an ID given by --upload-id passes the checks parseUploadPath
	// applies to one in the URL. #1744 follow-up: and those of
	// resume.ValidateUploadID, which refuses "\" and ".." too, so one rule
	// says what an upload ID is before any request.
	if *uploadID == "uploads" || resume.ValidateUploadID(*uploadID) != nil {
		from := "--upload-id"
		if len(args) > 0 {
			from = "the upload ID in " + args[0]
		}
		return fmt.Errorf("%w: %s %q is not an upload ID (an upload ID holds no \"/\", \"\\\" or \"..\", and isn't \"uploads\")",
			ErrUsage, from, *uploadID)
	}
	return nil
}

// parseUploadURL resolves the S3_URL of a command that reads one upload
// (restore, download, browse, shell, the dvc commands, and a restore job saved
// before #917) by resolveUploadTarget, the rule info, list, delete and verify
// use (#1238): s3://bucket/prefix/uploads/<id>, or s3://bucket/uploads/<id> for
// an upload at a bucket root. Anything else, a bare upload ID included, is a
// usage error. Those commands each had their own parse, which read
// s3://bucket/prefix as the upload ID "prefix" and s3://bucket/uploads/<id> as
// the upload ID "uploads/<id>", so both 404ed.
func parseUploadURL(s3URL string) (bucket, prefix, uploadID string, err error) {
	err = resolveUploadTarget([]string{s3URL}, &bucket, &prefix, &uploadID)
	return bucket, prefix, uploadID, err
}

// parseVersionedTarget parses the S3_URL of restore or browse. With a
// --dataset-id it is the dataset's s3://bucket/prefix, and the version picks
// the upload; otherwise it is one upload's URL (parseUploadURL).
func parseVersionedTarget(s3URL, datasetID string) (bucket, prefix, uploadID string, err error) {
	if datasetID == "" {
		return parseUploadURL(s3URL)
	}
	if bucket, prefix, err = parseS3URL(s3URL); err != nil {
		return "", "", "", fmt.Errorf("%w: invalid S3 URL: %w", ErrUsage, err)
	}
	return bucket, prefix, "", nil
}

// compressionShareText is m's stored size as a share of its files' size, such
// as "27.0% of original" (#1447). A manifest written before v0.51.0 recorded a
// placeholder ratio, so the share comes from its chunk sizes.
func compressionShareText(m *manifest.Manifest) string {
	r, ok := m.AchievedCompressionRatio()
	if !ok {
		return "share of original not recorded"
	}
	return fmt.Sprintf("%.1f%% of original", r*100)
}

// compressionRatioText is m's compression as "3.70:1 (27.0% of original)"
// (#1447).
func compressionRatioText(m *manifest.Manifest) string {
	r, ok := m.AchievedCompressionRatio()
	switch {
	case !ok:
		return "not recorded (written before v0.51.0)"
	case r <= 0:
		return compressionShareText(m)
	}
	return fmt.Sprintf("%.2f:1 (%s)", 1/r, compressionShareText(m))
}

// compressionLevelText is m's compression_level as info shows it (#1447): the
// level most chunks were compressed at, "none" when no chunk was, and "not
// recorded" for the placeholder a writer before v0.51.0 left.
func compressionLevelText(m *manifest.Manifest) string {
	switch {
	case m.PlaceholderCompression():
		return "not recorded (written before v0.51.0)"
	case m.CompressionLevel <= 0:
		return "none (no chunk was compressed)"
	}
	return fmt.Sprintf("%d (the level most chunks were compressed at)", m.CompressionLevel)
}

// uploadURL returns the s3://bucket/prefix/uploads/<id> URL that info, list,
// verify and delete accept, without the empty segment a root prefix would add.
func uploadURL(bucket, prefix, uploadID string) string {
	if p := manifest.NormalizePrefix(prefix); p != "" {
		return fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, p, uploadID)
	}
	return fmt.Sprintf("s3://%s/uploads/%s", bucket, uploadID)
}
