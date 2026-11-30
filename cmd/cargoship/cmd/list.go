package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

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
	)

	cmd := &cobra.Command{
		Use:   "list [s3://bucket/prefix/uploads/upload-id]",
		Short: "List files from a CargoShip upload using the manifest",
		Args:  cobra.MaximumNArgs(1),
		Long: `Query and display files from a CargoShip upload without downloading archives.

The list command downloads the lightweight manifest.json.gz file (~30KB) from S3
and displays all uploaded files with their locations and metadata.

The upload is named by its S3 URL, as upload prints it, or by --bucket,
--prefix and --upload-id.

Examples:
  # List all files from an upload
  cargoship list s3://my-bucket/cargoship/uploads/20231208-123456-abcd1234

  # Using flags
  cargoship list --bucket my-bucket --prefix cargoship --upload-id 20231208-123456-abcd1234

  # List files matching a pattern
  cargoship list s3://my-bucket/cargoship/uploads/20231208-123456-abcd1234 --pattern "*.log"

  # Verbose output with chunk and shard information
  cargoship list s3://my-bucket/cargoship/uploads/20231208-123456-abcd1234 --verbose
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			// #994: the URL form upload prints as its next step, or the flags.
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
			fmt.Printf("Downloading manifest: s3://%s/%s/uploads/%s/\n", bucket, prefix, uploadID)

			m, err := manifest.DownloadFromS3WithDecryption(ctx, s3Client, kmsClient, bucket, prefix, uploadID)
			if err != nil {
				return fmt.Errorf("failed to download manifest from S3: %w", err)
			}

			// Create query interface
			query := manifest.NewManifestQuery(m)

			// Filter files by pattern using ManifestQuery API
			files := query.ListFiles(pattern)

			// Calculate total compressed size from shards
			var totalCompressedSize int64
			for _, shard := range m.Shards {
				totalCompressedSize += shard.CompressedSize
			}

			// Display results
			fmt.Printf("\n📦 Upload: %s\n", m.UploadID)
			fmt.Printf("📅 Created: %s\n", m.CreatedAt.Format(time.RFC3339))
			if !m.CompletedAt.IsZero() {
				fmt.Printf("✅ Completed: %s\n", m.CompletedAt.Format(time.RFC3339))
			}
			fmt.Printf("📊 Stats: %d files, %d chunks, %d shards\n",
				m.TotalFiles, m.TotalChunks, m.ShardCount)
			fmt.Printf("💾 Size: %s uncompressed, %s compressed (%.1f%% ratio)\n",
				humanize.Bytes(uint64(m.TotalBytes)),
				humanize.Bytes(uint64(totalCompressedSize)),
				m.CompressionRatio*100)

			if pattern != "" {
				fmt.Printf("\n🔍 Filtered to %d files matching '%s':\n\n", len(files), pattern)
			} else {
				fmt.Printf("\n📄 Files (%d total):\n\n", len(files))
			}

			// Display files
			for i, file := range files {
				if verbose {
					// Verbose output with full details
					fmt.Printf("[%d] %s\n", i+1, file.Path)
					fmt.Printf("    Size: %s\n", humanize.Bytes(uint64(file.Size)))
					fmt.Printf("    Modified: %s\n", file.ModTime.Format(time.RFC3339))
					fmt.Printf("    Chunk: %d, Shard: %d\n", file.ChunkID, file.ShardID)
					fmt.Printf("    S3 Key: %s\n", file.S3Key)
					fmt.Println()
				} else {
					// Compact output
					fmt.Printf("%-80s %10s  %s\n",
						truncate(file.Path, 80),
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
	cmd.Flags().StringVar(&pattern, "pattern", "", "Filter files by glob pattern (e.g., '*.log')")
	cmd.Flags().BoolVar(&verbose, "verbose", false, "Show verbose output with full file details")
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)

	return cmd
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
