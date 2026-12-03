package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/charmbracelet/lipgloss"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

var (
	analyzeFormat         string
	analyzeRegion         string
	analyzeProfile        string
	showSavings           bool
	analyzeSampleSize     int
	analyzeEnableSampling bool
	analyzeShowProgress   bool
	analyzeEndpointURL    string // Issue #170 Phase 3: S3-compatible endpoint
	analyzeProvider       string // Issue #170 Phase 3: Storage provider (aws, wasabi, b2, minio)
)

// NewAnalyzeCmd creates the analyze command for existing S3 bucket cost analysis
func NewAnalyzeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "analyze <s3://bucket[/prefix]>",
		Short: "Analyze existing S3 storage and show potential CargoShip savings",
		Long: `Analyze an existing S3 bucket and calculate how much CargoShip could save.

This command scans your existing S3 storage, calculates current costs, and shows
potential savings from migrating to CargoShip's chunked format.

Supports AWS S3 and S3-compatible providers (Wasabi, Backblaze B2, MinIO).

Examples:
  # AWS S3
  cargoship analyze s3://my-bucket
  cargoship analyze s3://my-bucket/data --show-savings
  cargoship analyze s3://my-bucket --format json
  cargoship analyze s3://my-bucket --sampling --sample-size 10000
  cargoship analyze s3://my-bucket --region us-west-2

  # Wasabi
  cargoship analyze s3://my-bucket --provider wasabi --endpoint-url https://s3.wasabisys.com

  # Backblaze B2
  cargoship analyze s3://my-bucket --provider b2 --endpoint-url https://s3.us-west-002.backblazeb2.com

  # MinIO (self-hosted)
  cargoship analyze s3://my-bucket --provider minio --endpoint-url https://minio.example.com`,
		Args: cobra.ExactArgs(1),
		RunE: runAnalyze,
	}

	cmd.Flags().StringVarP(&analyzeFormat, "format", "f", "table", "Output format (table, json)")
	cmd.Flags().StringVar(&analyzeRegion, "region", "", regionFlagUsage)
	cmd.Flags().StringVar(&analyzeProfile, "profile", "", "AWS profile to use")
	cmd.Flags().BoolVar(&showSavings, "show-savings", true, "Show the estimated savings from migrating to CargoShip")
	cmd.Flags().IntVar(&analyzeSampleSize, "sample-size", 10000, "Sample size for quick estimates (when --sampling enabled)")
	cmd.Flags().BoolVar(&analyzeEnableSampling, "sampling", false, "Use sampling mode for quick estimates on large buckets")
	cmd.Flags().BoolVar(&analyzeShowProgress, "progress", true, "Show progress during bucket scan")

	// Issue #170 Phase 3: S3-compatible storage support
	cmd.Flags().StringVar(&analyzeEndpointURL, "endpoint-url", "", "S3-compatible endpoint URL (for Wasabi, B2, MinIO, etc.)")
	cmd.Flags().StringVar(&analyzeProvider, "provider", "aws", "Storage provider (aws, wasabi, b2, minio, custom)")

	return cmd
}

func runAnalyze(cmd *cobra.Command, args []string) error {
	s3URL := args[0]

	// Parse S3 URL
	bucket, prefix, err := s3pkg.ParseS3URL(s3URL)
	if err != nil {
		return fmt.Errorf("invalid S3 URL: %w", err)
	}

	// Issue #170 Phase 3: Validate storage provider
	provider, err := costs.ValidateProvider(analyzeProvider)
	if err != nil {
		return err
	}

	// #894: with --format json, stdout is the JSON report alone.
	var progress io.Writer = os.Stdout
	if analyzeFormat == "json" {
		progress = os.Stderr
	}

	_, _ = fmt.Fprintf(progress, "Analyzing S3 bucket: s3://%s", bucket)
	if prefix != "" {
		_, _ = fmt.Fprintf(progress, "/%s", prefix)
	}
	if provider != costs.ProviderAWS {
		_, _ = fmt.Fprintf(progress, " (Provider: %s)", analyzeProvider)
	}
	_, _ = fmt.Fprintln(progress)

	ctx := context.Background()

	// Load AWS configuration. #986: the region is --region, else AWS_REGION /
	// the profile, else the bucket's own. Issue #170 Phase 3: a custom endpoint
	// for an S3-compatible provider is set before the bucket-region lookup, so
	// that lookup goes to the provider, not to AWS.
	loadOpts := cargoconfig.RegionalConfigOptions{Region: analyzeRegion, Profile: analyzeProfile, Bucket: bucket}
	if analyzeEndpointURL != "" {
		loadOpts.LoadOptions = append(loadOpts.LoadOptions, awsconfig.WithBaseEndpoint(analyzeEndpointURL))
		_, _ = fmt.Fprintf(progress, "Using custom endpoint: %s\n", analyzeEndpointURL)
	}
	awsCfg, err := loadAWSConfigWith(ctx, loadOpts)
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Create S3 client. The region prices the bucket, so settle it on the
	// bucket's real region first.
	s3Client := newS3Client(awsCfg)
	region := settleBucketRegion(ctx, s3Client, bucket)
	if analyzeRegion == "" {
		_, _ = fmt.Fprintf(progress, "Region: %s\n", region)
	}

	// Create bucket scanner
	scanConfig := &s3pkg.BucketScanConfig{
		Bucket:           bucket,
		Prefix:           prefix,
		EnableSampling:   analyzeEnableSampling,
		SampleSize:       analyzeSampleSize,
		Concurrency:      1,
		ProgressInterval: 2 * time.Second,
	}

	scanner := s3pkg.NewBucketScanner(s3Client, scanConfig)

	// Set up progress callback
	if analyzeShowProgress {
		scanner.SetProgressCallback(func(stats *s3pkg.BucketStats) {
			_, _ = fmt.Fprintf(progress, "\rScanning... Objects: %s | Size: %s",
				humanize.Comma(stats.ObjectCount),
				humanize.Bytes(uint64(stats.TotalSize)))
		})
	}

	// Create cost calculator. It prices from the built-in table, and says so
	// on stderr, once per class (#1391).
	calculator := costs.NewCalculator(region).WarnFallbacks(pricingfallback.NewNotifier(cmd.ErrOrStderr(), time.Now).Warn)

	// Issue #170 Phase 3: Create S3 analyzer with provider information
	analyzer := costs.NewS3AnalyzerWithProvider(calculator, scanner, region, provider)

	// Analyze costs
	if analyzeShowProgress {
		_, _ = fmt.Fprintln(progress, "Analyzing bucket costs...")
	}

	result, err := analyzer.Analyze(ctx)
	if err != nil {
		return fmt.Errorf("failed to analyze costs: %w", err)
	}

	// Set bucket name and prefix
	result.BucketName = bucket
	result.Prefix = prefix

	// Output results
	switch analyzeFormat {
	case "json":
		return outputAnalysisJSON(result)
	case "table":
		return outputAnalysisTable(result, showSavings)
	default:
		return fmt.Errorf("unsupported format: %s", analyzeFormat)
	}
}

// outputAnalysisJSON outputs analysis results in JSON format
func outputAnalysisJSON(result *costs.S3AnalysisResult) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}

// outputAnalysisTable outputs analysis results in table format
func outputAnalysisTable(result *costs.S3AnalysisResult, showSavings bool) error {
	// Define styles
	titleStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("86"))

	headerStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("212"))

	valueStyle := lipgloss.NewStyle().
		Foreground(lipgloss.Color("252"))

	savingsStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("82"))

	warningStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("214"))

	// Header
	fmt.Println()
	fmt.Println(titleStyle.Render("═══════════════════════════════════════════════════════════"))
	fmt.Println(titleStyle.Render("📊 S3 COST ANALYSIS"))
	fmt.Println(titleStyle.Render("═══════════════════════════════════════════════════════════"))
	fmt.Println()

	// Bucket information
	fmt.Printf("%s: %s\n", headerStyle.Render("Bucket"), valueStyle.Render(fmt.Sprintf("s3://%s", result.BucketName)))
	if result.Prefix != "" {
		fmt.Printf("%s: %s\n", headerStyle.Render("Prefix"), valueStyle.Render(result.Prefix))
	}
	fmt.Printf("%s: %s\n", headerStyle.Render("Region"), valueStyle.Render(result.Region))
	if result.IsSampled {
		fmt.Printf("%s: %s (based on %s sample)\n",
			warningStyle.Render("Note"),
			warningStyle.Render("Estimated values"),
			humanize.Comma(int64(result.BucketStats.SampleSize)))
	}
	fmt.Println()

	// Bucket statistics
	fmt.Println(headerStyle.Render("📦 Bucket Statistics:"))
	fmt.Printf("   Total Objects:        %s\n", humanize.Comma(result.BucketStats.ObjectCount))
	fmt.Printf("   Total Size:           %s\n", humanize.Bytes(uint64(result.BucketStats.TotalSize)))
	fmt.Printf("   Average Object Size:  %s\n", humanize.Bytes(uint64(result.BucketStats.AverageSize)))
	fmt.Println()

	// File size distribution
	fmt.Println(headerStyle.Render("📏 Size Distribution:"))
	fmt.Printf("   Small (<1 MB):        %s\n", humanize.Comma(result.BucketStats.SmallFiles))
	fmt.Printf("   Medium (1-100 MB):    %s\n", humanize.Comma(result.BucketStats.MediumFiles))
	fmt.Printf("   Large (100MB-1GB):    %s\n", humanize.Comma(result.BucketStats.LargeFiles))
	fmt.Printf("   Huge (>1 GB):         %s\n", humanize.Comma(result.BucketStats.HugeFiles))
	fmt.Println()

	// Storage class distribution
	if len(result.BucketStats.StorageClassCounts) > 0 {
		fmt.Println(headerStyle.Render("💾 Storage Class Distribution:"))
		for class, count := range result.BucketStats.StorageClassCounts {
			sizeBytes := result.BucketStats.StorageClassSizes[class]
			fmt.Printf("   %-25s %12s  (%s)\n",
				class,
				humanize.Comma(count),
				humanize.Bytes(uint64(sizeBytes)))
		}
		fmt.Println()
	}

	// Current costs
	fmt.Println(titleStyle.Render("💰 CURRENT MONTHLY COSTS"))
	fmt.Println(titleStyle.Render("═══════════════════════════════════════════════════════════"))
	fmt.Println()

	fmt.Printf("   Storage Cost:         $%.2f\n", result.CurrentCosts.StorageCost)
	if result.CurrentCosts.MonitoringFees > 0 {
		fmt.Printf("   Monitoring Fees:      $%.2f  %s\n",
			result.CurrentCosts.MonitoringFees,
			warningStyle.Render("(INTELLIGENT_TIERING)"))
	}
	fmt.Printf("   Request Costs:        $%.2f  (estimated)\n", result.CurrentCosts.RequestCosts)
	fmt.Println()
	fmt.Printf("   %s:  %s\n",
		headerStyle.Render("Total Monthly Cost"),
		valueStyle.Render(fmt.Sprintf("$%.2f", result.CurrentCosts.TotalMonthlyCost)))
	fmt.Printf("   %s: %s\n",
		headerStyle.Render("Annual Cost"),
		valueStyle.Render(fmt.Sprintf("$%.2f", result.CurrentCosts.TotalAnnualCost)))
	fmt.Println()

	// Savings analysis (if requested)
	if showSavings && result.Savings != nil {
		fmt.Println(titleStyle.Render("🎯 CARGOSHIP SAVINGS POTENTIAL"))
		fmt.Println(titleStyle.Render("═══════════════════════════════════════════════════════════"))
		fmt.Println()

		fmt.Println(headerStyle.Render("📦 After migrating to CargoShip (estimated):"))
		fmt.Printf("├─ Chunks:                %s (from %s objects)\n",
			humanize.Comma(int64(result.ProjectedCosts.EstimatedChunks)),
			humanize.Comma(result.BucketStats.ObjectCount))
		fmt.Printf("├─ Total Size:            %s (same)\n",
			humanize.Bytes(uint64(result.BucketStats.TotalSize)))
		fmt.Printf("└─ Projected Monthly Cost: %s\n",
			savingsStyle.Render(fmt.Sprintf("$%.2f", result.ProjectedCosts.TotalMonthlyCost)))
		fmt.Printf("   ├─ Storage:            $%.2f (same)\n", result.ProjectedCosts.StorageCost)
		if result.ProjectedCosts.MonitoringFees > 0 {
			reductionPct := 100.0 * (1.0 - result.ProjectedCosts.MonitoringFees/result.CurrentCosts.MonitoringFees)
			fmt.Printf("   ├─ Monitoring fees:    %s  %s\n",
				savingsStyle.Render(fmt.Sprintf("$%.2f", result.ProjectedCosts.MonitoringFees)),
				savingsStyle.Render(fmt.Sprintf("(%.1f%% reduction!)", reductionPct)))
		} else {
			fmt.Printf("   ├─ Monitoring fees:    $%.2f\n", result.ProjectedCosts.MonitoringFees)
		}
		// Show request costs as FREE when amortized (Issue #170 Phase 2)
		if result.ProjectedCosts.RequestCosts < 0.01 {
			fmt.Printf("   └─ Request costs:      %s\n", savingsStyle.Render("FREE (amortized)"))
		} else {
			fmt.Printf("   └─ Request costs:      $%.2f\n", result.ProjectedCosts.RequestCosts)
		}
		fmt.Println()

		// Savings summary (Issue #170 Phase 2: More compact format)
		fmt.Printf("🎯 %s:  %s %s\n",
			savingsStyle.Render("Monthly Savings"),
			savingsStyle.Render(fmt.Sprintf("$%.2f", result.Savings.MonthlySavings)),
			savingsStyle.Render(fmt.Sprintf("(%.1f%% reduction)", result.Savings.SavingsPercentage)))
		fmt.Printf("📅 %s:   %s\n",
			savingsStyle.Render("Annual Savings"),
			savingsStyle.Render(fmt.Sprintf("$%.2f", result.Savings.AnnualSavings)))
		fmt.Println()

		// Savings breakdown
		if result.Savings.MonitoringFeeSavings > 0 || result.Savings.MinimumSizeSavings > 0 {
			fmt.Println(headerStyle.Render("📊 Savings Breakdown:"))
			if result.Savings.MonitoringFeeSavings > 0 {
				fmt.Printf("   Monitoring fees:      $%.2f/month\n", result.Savings.MonitoringFeeSavings)
			}
			if result.Savings.MinimumSizeSavings > 0 {
				fmt.Printf("   Minimum size penalty: $%.2f/month\n", result.Savings.MinimumSizeSavings)
			}
			if result.Savings.RequestCostSavings > 0 {
				fmt.Printf("   Request costs:        $%.2f/month\n", result.Savings.RequestCostSavings)
			}
			fmt.Println()
		}

		// Migration cost and time (Issue #170 Phase 2: More compact + time estimation)
		if result.MigrationCost != nil {
			fmt.Printf("💰 %s:  %s\n",
				headerStyle.Render("One-time Migration Cost"),
				valueStyle.Render(fmt.Sprintf("$%.2f", result.MigrationCost.TotalCost)))

			// Payback period
			if result.Savings.PaybackPeriodDays < 1 {
				fmt.Printf("⏱️  %s: %s\n",
					headerStyle.Render("Payback Period"),
					savingsStyle.Render(fmt.Sprintf("%.1f hours (IMMEDIATE ROI!)", result.Savings.PaybackPeriodDays*24)))
			} else if result.Savings.PaybackPeriodDays < 30 {
				fmt.Printf("⏱️  %s: %s\n",
					headerStyle.Render("Payback Period"),
					savingsStyle.Render(fmt.Sprintf("%.0f days", result.Savings.PaybackPeriodDays)))
			} else {
				fmt.Printf("⏱️  %s: %s\n",
					headerStyle.Render("Payback Period"),
					savingsStyle.Render(fmt.Sprintf("%.1f months", result.Savings.PaybackPeriodDays/30)))
			}

			// Migration time estimation (Issue #170 Phase 2)
			// Assume 100 MB/s throughput (conservative for S3-to-S3)
			sizeGB := float64(result.BucketStats.TotalSize) / (1024 * 1024 * 1024)
			throughputMBps := 100.0
			estimatedHours := (sizeGB * 1024) / (throughputMBps * 3600)
			if estimatedHours < 1 {
				fmt.Printf("🚀 %s: %s\n",
					headerStyle.Render("Estimated Migration Time"),
					valueStyle.Render(fmt.Sprintf("%.0f minutes", estimatedHours*60)))
			} else if estimatedHours < 24 {
				fmt.Printf("🚀 %s: %s\n",
					headerStyle.Render("Estimated Migration Time"),
					valueStyle.Render(fmt.Sprintf("%.1f hours", estimatedHours)))
			} else {
				fmt.Printf("🚀 %s: %s\n",
					headerStyle.Render("Estimated Migration Time"),
					valueStyle.Render(fmt.Sprintf("%.1f days", estimatedHours/24)))
			}
			fmt.Println()
		}
	}

	// Recommendations
	if len(result.Recommendations) > 0 {
		fmt.Println(titleStyle.Render("💡 RECOMMENDATIONS"))
		fmt.Println(titleStyle.Render("═══════════════════════════════════════════════════════════"))
		fmt.Println()
		for _, rec := range result.Recommendations {
			fmt.Printf("   • %s\n", rec)
		}
		fmt.Println()
	}

	return nil
}
