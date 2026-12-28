package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// NewListCmd creates the 'list' command for querying uploaded files
func NewListCmd() *cobra.Command {
	var (
		bucket   string
		prefix   string
		uploadID string
		pattern  string
		verbose  bool
		region   string
		asJSON   bool

		allowRelocated bool         // #1426
		trustKeys      manifestKeys // #2300
	)

	cmd := &cobra.Command{
		Use:   "list [s3://bucket/prefix/uploads/upload-id]",
		Short: "List files from a CargoShip upload using the manifest",
		Args:  cobra.MaximumNArgs(1),
		Long: `Query and display files from a CargoShip upload without downloading archives.

The list command downloads only the upload's manifest (none of its data) from S3
and displays all uploaded files with their locations and metadata.

The upload is named by its S3 URL, as upload prints it, or by --bucket,
--prefix and --upload-id. A flag given with the URL must agree with it.

Examples:
  # List all files from an upload
  cargoship list s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718

  # Using flags
  cargoship list --bucket my-bucket --prefix cargoship --upload-id 20261201-a1b2c3d4e5f60718

  # List files matching a pattern
  cargoship list s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --pattern "*.log"

  # Verbose output with chunk and shard information
  cargoship list s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --verbose

  # One JSON document on stdout, for scripts
  cargoship list s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --json

JSON output (--json):
  stdout is one JSON object; the progress line goes to stderr. Fields:
  upload_id, bucket, prefix, created_at, completed_at (once complete),
  total_files, total_bytes, compressed_bytes, direct, stored_bytes, chunks
  and shards (the whole upload), pattern (with --pattern), and files: the
  listed files, each with path, size, mod_time, chunk_id, shard_id and s3_key.
  direct is true for an upload that stores each file as its own object, not
  compressed; its stored_bytes is the files' size, and a chunked upload's is
  compressed_bytes.

  An incremental version (a sync) is listed as the whole dataset as of that
  version, as restore reads it: the totals, chunks and files include the
  files it reads from earlier versions. Its JSON adds incremental (true),
  version_files and version_bytes (what the version itself stored); shards
  is the version's own.

  mixed_source_roots says how the dataset's files don't share one source
  root, as the warning on stderr does: roots, each with source_path and the
  upload_ids of the versions that record it, newest first; or, for a
  compacted chain, outside_root, with source_path, files and first. It is
  left out when the files share one root.
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			// #994: the URL form upload prints as its next step, or the flags.
			if err := resolveUploadTarget(args, &bucket, &prefix, &uploadID); err != nil {
				return err
			}
			// #1433: a malformed pattern matched nothing and listed "0 files".
			if err := manifest.ValidatePattern(pattern); err != nil {
				return fmt.Errorf("%w: --pattern: %v", ErrUsage, err)
			}

			// Load AWS config
			cfg, err := loadAWSConfig(ctx, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}

			s3Client := newS3Client(cfg)

			// Create KMS client for encrypted manifest support (Issue #163)
			kmsClient := newKMSClient(cfg, s3Client, bucket)

			// Download manifest from S3 (supports both encrypted and regular manifests).
			// With --json, stdout carries only the result document.
			progress := cmd.OutOrStdout()
			if asJSON {
				progress = cmd.ErrOrStderr()
			}
			_, _ = fmt.Fprintf(progress, "Downloading manifest: s3://%s/%s/uploads/%s/\n", bucket, prefix, uploadID)

			// #1433: an incremental version's own manifest holds only its
			// delta, so list reported the files it changed as the upload's
			// files. It now lists the whole dataset as of this version, as
			// restore, download and shell read it (#975).
			m, es, err := resolveEffectiveManifest(ctx, s3Client, kmsClient, bucket, prefix, uploadID, allowRelocated)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprint(progress, relocatedNote(uploadID, es.relocatedFrom))
			_, _ = fmt.Fprint(progress, rootedNote(uploadID, es.form))             // #2132
			_, _ = fmt.Fprint(progress, es.mixedRoots.warning(progress, uploadID)) // #1713
			// #2300: list reads no data, so it judges the keys its encrypted
			// manifests are sealed under only as far as that reads none, and
			// warns; #2421 review 2: with a HEAD of each plaintext manifest
			// over an encrypted one.
			notes, kerr := manifest.CheckManifestKeys(ctx, s3Client, es.chain, trustKeys)
			warnManifestKeys(cmd.ErrOrStderr(), notes, kerr)
			// #2017 review round 2: a file under two spellings of the root,
			// and what a restore does with it, said before a restore refuses.
			copies := manifest.CopiesUnderRootSpellings(m)
			_, _ = fmt.Fprint(cmd.ErrOrStderr(), spelledCopiesNote(cmd.ErrOrStderr(), uploadID, copies))

			// Create query interface
			query := manifest.NewManifestQuery(m)

			// Filter files by pattern using ManifestQuery API
			files := query.ListFiles(pattern)

			totalCompressedSize := compressedSizeOf(m, es.chained)

			if asJSON {
				r := newListResult(m, bucket, prefix, pattern, totalCompressedSize, files)
				if es.chained {
					r.Incremental, r.VersionFiles, r.VersionBytes = true, es.own.TotalFiles, es.own.TotalBytes
				}
				r.MixedSourceRoots = es.mixedRoots.asJSON() // #1827
				r.RootSpellingCopies = spelledCopiesAsJSON(copies)
				return json.NewEncoder(cmd.OutOrStdout()).Encode(r)
			}

			// Display results
			termsafe.Printf("\n📦 Upload: %s\n", m.UploadID)
			termsafe.Printf("📅 Created: %s\n", m.CreatedAt.Format(time.RFC3339))
			if !m.CompletedAt.IsZero() {
				termsafe.Printf("✅ Completed: %s\n", m.CompletedAt.Format(time.RFC3339))
			}
			direct := m.IsDirectUpload()
			if direct {
				// #1310: one object per file, as it is; there is no
				// compressed size, and no chunks or shards.
				objects, stored := m.DirectObjects()
				termsafe.Printf("📊 Stats: %d files, %s\n", m.TotalFiles, manifest.DirectStorageLabel)
				termsafe.Printf("💾 Size: %s, stored in %s objects (%s)\n",
					humanize.Bytes(uint64(m.TotalBytes)), humanize.Comma(int64(objects)), humanize.Bytes(uint64(stored)))
			} else if es.chained {
				// The chunks of every version the files are read from; the
				// shard count and ratio are the newest version's own.
				termsafe.Printf("📊 Stats: %d files, %d chunks\n", m.TotalFiles, m.TotalChunks)
				termsafe.Printf("💾 Size: %s uncompressed, %s compressed\n",
					humanize.Bytes(uint64(m.TotalBytes)), humanize.Bytes(uint64(totalCompressedSize)))
			} else {
				termsafe.Printf("📊 Stats: %d files, %d chunks, %d shards\n",
					m.TotalFiles, m.TotalChunks, m.ShardCount)
				termsafe.Printf("💾 Size: %s uncompressed, %s compressed (%s)\n",
					humanize.Bytes(uint64(m.TotalBytes)),
					humanize.Bytes(uint64(totalCompressedSize)),
					compressionShareText(m)) // #1447
			}
			if es.chained {
				termsafe.Printf("🔗 %s: these are the whole dataset as of this version; "+
					"this version itself stores %d of them, and the rest are read from earlier versions\n",
					incrementalLabel(es.own), es.own.TotalFiles)
			}

			if pattern != "" {
				termsafe.Printf("\n🔍 Filtered to %d files matching '%s':\n\n", len(files), pattern)
			} else {
				termsafe.Printf("\n📄 Files (%d total):\n\n", len(files))
			}

			// Display files. #2879: each name on its row, on a terminal.
			out := termsafe.Stdout()
			for i, file := range files {
				if verbose {
					// Verbose output with full details
					termsafe.Printf("[%d] %s\n", i+1, termsafe.LineFor(out, file.Path))
					termsafe.Printf("    Size: %s\n", humanize.Bytes(uint64(file.Size)))
					termsafe.Printf("    Modified: %s\n", file.ModTime.Format(time.RFC3339))
					if !direct {
						termsafe.Printf("    Chunk: %d, Shard: %d\n", file.ChunkID, file.ShardID)
					}
					termsafe.Printf("    S3 Key: %s\n", termsafe.LineFor(out, file.S3Key))
					termsafe.Println()
				} else {
					// Compact output
					termsafe.Printf("%-80s %10s  %s\n",
						truncate(termsafe.LineFor(out, file.Path), 80),
						humanize.Bytes(uint64(file.Size)),
						file.ModTime.Format("2006-01-02 15:04"),
					)
				}
			}

			return nil
		},
	}

	cmd.Flags().StringVarP(&bucket, "bucket", "b", "", "S3 bucket name (or provide S3 URL as argument)")
	cmd.Flags().StringVarP(&prefix, "prefix", "p", "", "S3 prefix for upload (default: empty)")
	cmd.Flags().StringVarP(&uploadID, "upload-id", "u", "", "Upload ID to query (or provide S3 URL as argument)")
	cmd.Flags().StringVar(&pattern, "pattern", "", patternFlagUsage)
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show verbose output with full file details")
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	addAllowRelocatedFlag(cmd, &allowRelocated)
	addTrustManifestKeyFlag(cmd, &trustKeys)

	return cmd
}

// patternFlagUsage is the help of list's and download's --pattern (#1433).
const patternFlagUsage = "Filter files by glob pattern, matched against the path relative to the uploaded directory, " +
	"the full path, or the file name (e.g., '*.log', 'data/*.csv')"

// listResult is the document `list --json` prints (#1300).
type listResult struct {
	UploadID    string     `json:"upload_id"`
	Bucket      string     `json:"bucket"`
	Prefix      string     `json:"prefix"`
	CreatedAt   time.Time  `json:"created_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	// TotalFiles through Shards describe the whole upload, whatever --pattern
	// matched.
	TotalFiles      int64 `json:"total_files"`
	TotalBytes      int64 `json:"total_bytes"`
	CompressedBytes int64 `json:"compressed_bytes"`
	// Direct is true when the upload stores each file as its own object, as
	// it is, so it has no compressed size or chunks (#1310). StoredBytes is
	// what its data objects hold: the chunks' compressed size, or for a
	// direct upload the files' size.
	Direct      bool   `json:"direct"`
	StoredBytes int64  `json:"stored_bytes"`
	Chunks      int    `json:"chunks"`
	Shards      int    `json:"shards"`
	Pattern     string `json:"pattern,omitempty"`
	// Incremental is true for a version that chains through earlier ones
	// (#1433). The totals above and Files are then the whole dataset as of
	// this version; VersionFiles and VersionBytes are what the version's own
	// manifest stores, its delta.
	Incremental  bool  `json:"incremental,omitempty"`
	VersionFiles int64 `json:"version_files,omitempty"`
	VersionBytes int64 `json:"version_bytes,omitempty"`
	// MixedSourceRoots is how the dataset's files don't share one source root
	// (#1713), as the warning on stderr says it (#1827); left out when they do.
	MixedSourceRoots *mixedRootsJSON `json:"mixed_source_roots,omitempty"`
	// RootSpellingCopies is each file the dataset records under two or more
	// spellings of its source root, and what a restore does with it, as the
	// note on stderr says it (#2017 review round 2); left out when none is.
	RootSpellingCopies []spelledCopiesJSON `json:"root_spelling_copies,omitempty"`
	Files              []listFileJSON      `json:"files"`
}

// incrementalLabel names m, an incremental version, for list and info.
func incrementalLabel(m *manifest.Manifest) string {
	if m.VersionOrdinal > 0 {
		return fmt.Sprintf("Incremental version %d", m.VersionOrdinal)
	}
	return "Incremental version"
}

// compressedSizeOf returns the compressed size of m's chunks. An upload's
// shards record it; the effective manifest of an incremental version
// (chained) keeps only the newest version's shards, so its chunks are summed.
//
// #2679: so are those of a version dataset prune compacted, which names the
// chunks of the versions it merged (manifest.NamesOtherUploads) and keeps its
// own version's shards, as MergeChain writes it. list and info gave the own
// version's chunks alone, with every file's bytes for the uncompressed
// total, so info claimed a saving for data that didn't compress.
func compressedSizeOf(m *manifest.Manifest, chained bool) int64 {
	var n int64
	if !chained && !manifest.NamesOtherUploads(m) {
		for _, shard := range m.Shards {
			n += shard.CompressedSize
		}
		return n
	}
	for i := range m.Chunks {
		n += m.Chunks[i].CompressedSize
	}
	return n
}

// listFileJSON is one listed file.
type listFileJSON struct {
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
	ChunkID int       `json:"chunk_id"`
	ShardID int       `json:"shard_id"`
	S3Key   string    `json:"s3_key"`
}

// newListResult builds the --json document for m's listed files.
func newListResult(m *manifest.Manifest, bucket, prefix, pattern string, compressed int64, files []manifest.FileEntry) listResult {
	r := listResult{
		UploadID: m.UploadID, Bucket: bucket, Prefix: prefix, CreatedAt: m.CreatedAt,
		TotalFiles: m.TotalFiles, TotalBytes: m.TotalBytes, CompressedBytes: compressed,
		Chunks: m.TotalChunks, Shards: m.ShardCount, Pattern: pattern,
		Files: make([]listFileJSON, 0, len(files)),
	}
	r.Direct, r.StoredBytes = m.IsDirectUpload(), compressed
	if r.Direct {
		_, r.StoredBytes = m.DirectObjects()
	}
	if !m.CompletedAt.IsZero() {
		done := m.CompletedAt
		r.CompletedAt = &done
	}
	for _, f := range files {
		r.Files = append(r.Files, listFileJSON{Path: f.Path, Size: f.Size, ModTime: f.ModTime,
			ChunkID: f.ChunkID, ShardID: f.ShardID, S3Key: f.S3Key})
	}
	return r
}

// truncate truncates a string to maxLen characters, adding "..." if truncated
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}
