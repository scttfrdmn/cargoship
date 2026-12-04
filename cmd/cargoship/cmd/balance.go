package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

var (
	balanceFormat    string
	balanceThreshold float64
	balanceProfile   string
	balanceRegion    string
	balanceExecute   bool
	balanceDryRun    bool
	balanceTagChunks bool
)

// NewBalanceCmd creates the balance command for analyzing shard balance
func NewBalanceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "balance <s3://bucket/prefix/uploads/upload-id>",
		Short: "Analyze shard balance for an uploaded dataset",
		Long: `Analyze and rebalance shard distribution for a CargoShip upload.

This command downloads the manifest for an upload and analyzes the distribution
of files across shards. It identifies imbalanced shards and can automatically
rebalance them by redistributing files.

An upload is considered imbalanced if the largest shard is more than 2x the average
shard size (configurable with --threshold).

Examples:
  # Analyze shard balance only (read-only)
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4

  # Show what would be rebalanced without executing
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4 --dry-run

  # Execute rebalancing (redistributes files across shards)
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4 --execute

  # Check with custom threshold (3x instead of 2x)
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4 --threshold 3.0

  # Output as JSON
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4 --format json`,
		Args:    cobra.ExactArgs(1),
		PreRunE: refuseBalanceJSONRebalance,
		RunE:    runBalance,
	}

	cmd.Flags().StringVarP(&balanceFormat, "format", "f", "table", "Output format (table, json); json reports the analysis, not --dry-run or --execute")
	cmd.Flags().Float64Var(&balanceThreshold, "threshold", 2.0, "Imbalance threshold (max/avg ratio)")
	cmd.Flags().StringVar(&balanceProfile, "profile", "", "AWS profile to use")
	cmd.Flags().StringVar(&balanceRegion, "region", "", regionFlagUsage)
	cmd.Flags().BoolVar(&balanceExecute, "execute", false, "Execute rebalancing (modifies data)")
	cmd.Flags().BoolVar(&balanceDryRun, "dry-run", false, "Show rebalancing plan without executing")
	cmd.Flags().BoolVar(&balanceTagChunks, "tag-chunks", false, tagChunksFlagHelp) // #1077

	// Mark execute and dry-run as mutually exclusive
	cmd.MarkFlagsMutuallyExclusive("execute", "dry-run")

	return cmd
}

// refuseBalanceJSONRebalance refuses --format json with --dry-run or
// --execute (#1461). The rebalance report is text only, so --format json
// printed text tables on stdout where a script expected JSON. --format json
// reports the read-only analysis.
func refuseBalanceJSONRebalance(cmd *cobra.Command, _ []string) error {
	f, _ := cmd.Flags().GetString("format")
	if f != "json" {
		return nil
	}
	for _, mode := range []string{"dry-run", "execute"} {
		if on, _ := cmd.Flags().GetBool(mode); on {
			return fmt.Errorf("%w: --format json reports the balance analysis only, and --%s prints a text report; "+
				"drop --format json, or drop --%s for the JSON analysis", ErrUsage, mode, mode)
		}
	}
	return nil
}

func runBalance(cmd *cobra.Command, args []string) error {
	s3URL := args[0]

	// Parse S3 URL to extract bucket, prefix, and upload ID
	// Expected format: s3://bucket/prefix/uploads/upload-id
	bucket, fullPrefix, err := parseBalanceS3URL(s3URL)
	if err != nil {
		return fmt.Errorf("%w: invalid S3 URL: %w", ErrUsage, err) // #1463
	}

	// Extract upload ID and prefix from full path
	// Format: prefix/uploads/upload-id
	uploadID, prefix, err := extractUploadID(fullPrefix)
	if err != nil {
		return fmt.Errorf("%w: invalid upload path: %w (expected format: prefix/uploads/upload-id)", ErrUsage, err)
	}
	// #1463: checked only after the manifest had been read and analysed.
	if balanceFormat != "table" && balanceFormat != "json" {
		return fmt.Errorf("%w: unsupported --format %q (want table or json)", ErrUsage, balanceFormat)
	}

	ctx := context.Background()

	// Load AWS configuration (#986: --region, else AWS_REGION / the profile,
	// else the bucket's region)
	awsCfg, err := loadAWSConfigForProfile(ctx, balanceProfile, balanceRegion, bucket)
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Create S3 client
	s3Client := newS3Client(awsCfg)
	kmsClient := newKMSClient(awsCfg, s3Client, bucket)

	// #894: with --format json, stdout is the JSON report alone.
	var progress io.Writer = os.Stdout
	if balanceFormat == "json" {
		progress = os.Stderr
	}

	// Download manifest (decryption-aware: handles --encrypt-manifest uploads, #479)
	_, _ = fmt.Fprintf(progress, "📥 Downloading manifest from s3://%s/%s/uploads/%s/\n", bucket, prefix, uploadID)

	m, err := manifest.DownloadFromS3WithDecryption(ctx, s3Client, kmsClient, bucket, prefix, uploadID)
	if err != nil {
		return fmt.Errorf("failed to download manifest: %w", err)
	}

	_, _ = fmt.Fprintf(progress, "✓ Manifest loaded: %d files across %d shards\n\n", m.TotalFiles, m.ShardCount)

	if balanceExecute {
		if err := refuseRelocatedRebalance(m, bucket, prefix); err != nil {
			return err
		}
	}

	// If execute or dry-run, perform rebalancing
	if balanceExecute || balanceDryRun {
		return runRebalancing(ctx, m, s3Client, kmsClient, bucket, prefix, uploadID, balanceDryRun)
	}

	// Otherwise, just analyze balance
	balance, err := pipeline.AnalyzeShardBalance(m, balanceThreshold)
	if err != nil {
		return fmt.Errorf("failed to analyze balance: %w", err)
	}

	// Output results
	switch balanceFormat {
	case "json":
		return outputBalanceJSON(balance)
	case "table":
		pipeline.PrintShardBalance(balance)
		return nil
	default:
		return fmt.Errorf("unsupported format: %s", balanceFormat)
	}
}

// refuseRelocatedRebalance returns an error when the manifest of uploadID was
// read from somewhere other than the bucket and prefix it records: an upload
// copied or moved there. Rebalancing resolves chunks at the recorded prefix and
// stores the updated manifest at the recorded bucket and prefix, so --execute
// of a copy would rewrite the original's manifest (#1023 for the prefix, #1209
// for the bucket) while moving and deleting chunks where it was read.
func refuseRelocatedRebalance(m *manifest.Manifest, bucket, prefix string) error {
	recordedBucket := m.Bucket
	if recordedBucket == "" {
		recordedBucket = bucket
	}
	samePrefix := strings.Trim(m.Prefix, "/") == strings.Trim(prefix, "/")
	if recordedBucket == bucket && samePrefix {
		return nil
	}
	return fmt.Errorf("refusing to rebalance %s: its manifest records s3://%s/%s but was read from s3://%s/%s "+
		"(a copied or moved upload), and rebalancing would modify the upload at s3://%s/%s",
		m.UploadID, recordedBucket, m.Prefix, bucket, prefix, recordedBucket, m.Prefix)
}

// runRebalancing performs the rebalancing operation
func runRebalancing(ctx context.Context, m *manifest.Manifest, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID string, dryRun bool) error {
	// Configure rebalancing
	config := &pipeline.RebalanceConfig{
		ImbalanceThreshold: balanceThreshold,
		MinShardSize:       100 * 1024 * 1024, // 100MB
		DryRun:             dryRun,
		S3Client:           s3Client,
		Bucket:             bucket,
		Prefix:             prefix,
		UploadID:           uploadID,
		CompressionType:    m.CompressionType,
		StorageClass:       inferStorageClass(m),
		TagChunks:          balanceTagChunks, // #1077: opt-in lifecycle tag on new chunks
	}

	// Perform rebalancing
	result, err := pipeline.RebalanceShards(ctx, m, config)
	if err != nil {
		return fmt.Errorf("rebalancing failed: %w", err)
	}

	// Display results
	fmt.Printf("\n📊 Initial Balance:\n")
	pipeline.PrintShardBalance(&result.InitialBalance)

	if dryRun {
		fmt.Printf("\n🔍 Dry Run Results:\n")
		fmt.Printf("════════════════════════════════════════\n\n")
		if result.Plan != nil {
			fmt.Printf("Files to move:     %d\n", len(result.Plan.Moves))
			fmt.Printf("Total bytes:       %.2f GB\n", float64(result.Plan.TotalBytes)/(1024*1024*1024))
			fmt.Printf("Chunks affected:   %d\n", result.Plan.ChunksAffected)
			fmt.Printf("Shards affected:   %d\n", len(result.ShardsAffected))
			fmt.Printf("\n💡 %s\n", result.Recommendation)
		} else {
			fmt.Printf("💡 %s\n", result.Recommendation)
		}
		return nil
	}

	// Execution mode
	if !result.Success {
		return fmt.Errorf("rebalancing execution failed: %v", result.Error)
	}

	fmt.Printf("\n✅ Final Balance:\n")
	pipeline.PrintShardBalance(&result.FinalBalance)

	fmt.Printf("\n📝 Summary:\n")
	fmt.Printf("════════════════════════════════════════\n")
	fmt.Printf("Files moved:       %d\n", result.FilesReassigned)
	fmt.Printf("Shards affected:   %d\n", len(result.ShardsAffected))
	fmt.Printf("Imbalance ratio:   %.2fx → %.2fx\n",
		result.InitialBalance.ImbalanceRatio,
		result.FinalBalance.ImbalanceRatio)
	fmt.Printf("\n💡 %s\n\n", result.Recommendation)

	// Upload updated manifest
	fmt.Printf("📤 Uploading updated manifest...\n")
	if err := m.UploadToS3(ctx, s3Client, true); err != nil {
		return fmt.Errorf("failed to upload manifest (no chunks were deleted; the previous manifest is intact): %w", err)
	}

	// #1171: a pre-#1012 archive also has the old manifest at the legacy
	// "p//uploads/<id>/" key, which names the chunks deleted below. Remove it
	// first; if that fails, keep the chunks so the old manifest stays valid.
	// refuseRelocatedRebalance ensured the bucket UploadToS3 wrote to (the one
	// the manifest records) is the one it was read from (#1209).
	current := manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)
	legacy, lerr := pipeline.RemoveLegacyManifests(ctx, s3Client, bucket, m.Prefix, m.UploadID, current,
		func(ctx context.Context) error { return m.UploadToS3(ctx, s3Client, true) })
	for _, key := range legacy {
		fmt.Printf("🧹 Removed the pre-#1012 manifest s3://%s/%s\n", bucket, key)
	}
	if lerr != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Warning: %v\n", lerr)
		if len(result.ObsoleteChunkKeys) > 0 {
			_, _ = fmt.Fprintf(os.Stderr, "Warning: left the %d vacated chunk(s) in place: an older manifest of this upload may still name them\n",
				len(result.ObsoleteChunkKeys))
		}
		return fmt.Errorf("rebalanced, but a pre-#1012 manifest of %s could not be removed: %w", m.UploadID, lerr)
	}

	// #903: delete the vacated source chunks only now that the manifest that no
	// longer references them is stored.
	if len(result.ObsoleteChunkKeys) > 0 {
		all, unreadable, lerr := listUploadManifestsChecked(ctx, s3Client, kmsClient, bucket, prefix)
		deletable, warning := vacatedChunksToDelete(result.ObsoleteChunkKeys, all, unreadable, lerr, uploadID, prefix)
		if warning != "" {
			_, _ = fmt.Fprintf(os.Stderr, "Warning: %s\n", warning)
		}
		deleted, errs := pipeline.DeleteObsoleteChunks(ctx, s3Client, bucket, deletable)
		fmt.Printf("🧹 Deleted %d of %d vacated chunk(s)\n", deleted, len(result.ObsoleteChunkKeys))
		for _, err := range errs {
			_, _ = fmt.Fprintf(os.Stderr, "Warning: %v (left in place; nothing references it)\n", err)
		}
	}

	fmt.Printf("✅ Rebalancing complete!\n")
	return nil
}

// vacatedChunksToDelete returns the chunk keys a rebalance of upload self
// vacated that no other manifest in all (read from readPrefix) names, which are
// safe to delete, and a warning when it keeps any (#1022). A version that prune
// compacted names its former ancestors' chunks by key, so deleting a chunk the
// rebalanced upload no longer needs could still remove data that version reads.
// all, unreadable and listErr are the listing of the prefix: when it failed, or
// a manifest could not be read, every vacated chunk stays.
func vacatedChunksToDelete(keys []string, all []*manifest.Manifest, unreadable []unreadableManifest, listErr error,
	self, readPrefix string) (deletable []string, warning string) {
	switch {
	case listErr != nil:
		return nil, fmt.Sprintf("could not list the other uploads here (%v); left all %d vacated chunk(s) in place", listErr, len(keys))
	case len(unreadable) > 0:
		return nil, fmt.Sprintf("%d upload manifest(s) here could not be read (%s), so another upload may still read "+
			"the vacated chunks; left all %d in place", len(unreadable), unreadableSummary(unreadable), len(keys))
	}
	holders := manifest.ReferencingUploads(keys, all, readPrefix, self)
	if len(holders) == 0 {
		return keys, ""
	}
	others := make([]*manifest.Manifest, 0, len(all))
	for _, m := range all {
		if m.UploadID != self {
			others = append(others, m)
		}
	}
	deletable = keysNotNamedBy(keys, others, nil, readPrefix)
	return deletable, fmt.Sprintf("upload(s) %s still read some vacated chunks (a compacted version, or one that "+
		"reuses this upload's data); left %d in place", strings.Join(holders, ", "), len(keys)-len(deletable))
}

// inferStorageClass infers storage class from manifest metadata
func inferStorageClass(m *manifest.Manifest) types.StorageClass {
	// Check if any chunks specify a storage class
	// For now, default to STANDARD
	// TODO: Could be enhanced to detect from existing chunks
	return types.StorageClassStandard
}

// parseBalanceS3URL parses an S3 URL into bucket and prefix
func parseBalanceS3URL(s3URL string) (bucket, prefix string, err error) {
	if len(s3URL) < 5 || s3URL[:5] != "s3://" {
		return "", "", fmt.Errorf("URL must start with s3://")
	}

	path := s3URL[5:]
	slashIdx := -1
	for i, c := range path {
		if c == '/' {
			slashIdx = i
			break
		}
	}

	if slashIdx == -1 {
		return path, "", nil
	}

	bucket = path[:slashIdx]
	prefix = path[slashIdx+1:]

	// #1118: without leading or trailing slashes. Only one trailing slash
	// used to be removed.
	return bucket, manifest.NormalizePrefix(prefix), nil
}

// extractUploadID extracts upload ID and base prefix from a full path
// Input:  "data/uploads/20261201-a1b2c3d4"
// Output: "20261201-a1b2c3d4", "data"
//
// It is parseUploadPath, the rule every other command uses: balance had its own
// split at the first "/uploads/", which misread a prefix with an "uploads"
// segment of its own (#1340).
func extractUploadID(fullPath string) (uploadID, prefix string, err error) {
	prefix, uploadID, err = parseUploadPath(fullPath)
	return uploadID, prefix, err
}

// outputBalanceJSON outputs balance analysis in JSON format
func outputBalanceJSON(balance *pipeline.ShardBalance) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(balance)
}
