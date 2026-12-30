package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// NewCostCmd creates the 'cost' command for cost management
func NewCostCmd() *cobra.Command {
	var (
		// Common flags
		region     string
		jsonOutput bool

		// Estimate flags
		size         string
		storageClass string
		operation    string
		objects      int64

		// Report flags
		reportPeriod string
		outputFile   string

		// Project flags. Each subcommand binds its own variable: a shared one
		// takes the default of whichever flag is defined last (#1297).
		projectPeriod string
	)

	cmd := &cobra.Command{
		Use:   "cost",
		Short: "Cost management and budget tracking",
		Long: `Cost management and budget tracking for CargoShip uploads.

The cost command provides cost estimation, budget tracking, and pricing information:
- Estimate costs for planned uploads
- View budget status and spending
- Get current AWS pricing for your region

This replaces the standalone 'cargoship-cost' tool with integrated functionality.

Examples:
  # Estimate cost for uploading 100GB
  cargoship cost estimate --size 100GB --region us-west-2

  # Show budget status
  cargoship cost budget status

  # Get current pricing
  cargoship cost pricing --region us-west-2

  # Generate cost report
  cargoship cost report --period month
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// #3027: with no subcommand, only the help, so --json and --region
			// ask for what it never gives; they printed the help, exit 0, as
			// cost budget did (#2958). Set to false or "", they ask for nothing.
			if set := askingFlags(cmd, "json", "region"); len(set) > 0 {
				return fmt.Errorf("%w: %s only prints its help, so --%s can't apply; give a subcommand, such as "+
					"cost estimate or cost budget status", ErrUsage, cmd.CommandPath(), strings.Join(set, " and --"))
			}
			return cmd.Help()
		},
	}

	// Global flags
	cmd.PersistentFlags().StringVarP(&region, "region", "r", "", "AWS region (default: AWS_REGION / profile, else the config file's aws.region, else us-east-1; cost upload: else the bucket's region); not for cost budget or cost history, which read no prices")
	cmd.PersistentFlags().BoolVar(&jsonOutput, "json", false, "Output as JSON")

	// Estimate subcommand
	estimateCmd := &cobra.Command{
		Use:   "estimate",
		Args:  cobra.NoArgs,
		Short: "Estimate cost for a planned upload",
		Long: `Estimate storage costs before uploading.

Gives what the data costs each month it is kept (Monthly Cost: storage, and
INTELLIGENT_TIERING's monitoring fee) apart from what its upload costs, once
(One-Time Cost: the requests, and the data transfer in, which is free). First
Month is the two together, which is how the spend recorded after an upload is
figured. A cost budget's gate charges the storage to the end of the budget's
window instead, and the requests once. In --json they are monthly_cost,
one_time_cost and total_cost, each with a _list_net.

Prices them on:
- Data size (uncompressed)
- Storage class (STANDARD, INTELLIGENT_TIERING, GLACIER, etc.)
- Region-specific pricing
- The number of objects stored (--objects): each object is billed its
  requests (one PUT under 16 MiB, else a multipart upload in 64 MiB parts),
  the class's minimum size, GLACIER's and DEEP_ARCHIVE's 40 KB overhead, and
  INTELLIGENT_TIERING's monitoring fee. A direct upload stores one object per
  file, a chunked upload one per chunk. Without --objects the estimate assumes
  one per 100 MiB, and says so.
- Your contract pricing (cost_control.pricing in the config file): each cost
  is net of it, with the list price and the savings beside

Examples:
  # Estimate cost for 100GB upload
  cargoship cost estimate --size 100GB

  # Estimate with specific storage class
  cargoship cost estimate --size 500GB --storage-class GLACIER

  # 10 GB of INTELLIGENT_TIERING in 10,000 files, uploaded direct
  cargoship cost estimate --size 10GB --storage-class INTELLIGENT_TIERING --objects 10000

  # Estimate for different region
  cargoship cost estimate --size 1TB --region eu-west-1
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// #1464: the help offered download, which always failed with
			// "unsupported operation", after the AWS config had loaded.
			if operation != "upload" && operation != "archive" {
				return fmt.Errorf("%w: --operation %q: only upload is estimated (for a restore's cost, see 'cargoship restore --dry-run')",
					ErrUsage, operation)
			}
			if objects < 0 {
				return fmt.Errorf("%w: --objects %d: give a count of 0 or more (0: one per 100 MiB)", ErrUsage, objects)
			}
			return runCostEstimate(cmd.Context(), resolveRegion(cmd.Context(), region), size, objects, storageClass, operation, jsonOutput)
		},
	}
	estimateCmd.Flags().StringVar(&size, "size", "", "Data size (e.g., 100GB, 500MB, 1TB) (required)")
	estimateCmd.Flags().StringVar(&storageClass, "storage-class", "STANDARD", "Storage class (STANDARD, STANDARD_IA, GLACIER, etc.)")
	estimateCmd.Flags().StringVar(&operation, "operation", "upload", "Operation to estimate: upload, the only one")
	estimateCmd.Flags().Int64Var(&objects, "objects", 0,
		"Data objects the upload stores: one per file for a direct upload, one per chunk otherwise (0: assume one per 100 MiB)")
	if err := estimateCmd.MarkFlagRequired("size"); err != nil {
		panic(fmt.Sprintf("failed to mark size flag as required: %v", err))
	}

	// Upload subcommand - Show actual costs for specific uploads
	uploadCmd := &cobra.Command{
		Use:   "upload [s3://bucket/prefix/uploads/upload-id]",
		Args:  cobra.MaximumNArgs(1),
		Short: "Show actual cost for a specific upload",
		Long: `Display actual storage costs for a CargoShip upload.

Query the manifest to calculate real costs based on:
- Actual compressed size stored in S3
- Storage duration (from CreatedAt timestamp)
- Region and storage class
- Compression savings achieved

Name the upload by the URL upload prints, or with --bucket, --prefix and
--upload-id.

Examples:
  # Show cost for specific upload
  cargoship cost upload s3://my-bucket/archives/uploads/20261201-a1b2c3d4e5f60718

  # The same upload, named with flags
  cargoship cost upload --bucket my-bucket --prefix archives --upload-id 20261201-a1b2c3d4e5f60718

  # JSON output
  cargoship cost upload s3://my-bucket/archives/uploads/20261201-a1b2c3d4e5f60718 --json
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			bucket, _ := cmd.Flags().GetString("bucket")
			prefix, _ := cmd.Flags().GetString("prefix")
			uploadID, _ := cmd.Flags().GetString("upload-id")
			showSavings, _ := cmd.Flags().GetBool("show-savings")
			// #1449: the URL the other commands take. Only the flags used to be
			// accepted, and --prefix defaulted to "cargoship".
			if err := resolveUploadTarget(args, &bucket, &prefix, &uploadID); err != nil {
				return err
			}
			return runCostUpload(cmd.Context(), cmd.ErrOrStderr(), region, bucket, prefix, uploadID, showSavings, jsonOutput)
		},
	}
	uploadCmd.Flags().String("bucket", "", "S3 bucket name (or give the upload's URL)")
	uploadCmd.Flags().String("prefix", "", "S3 prefix of the upload (default: empty, the bucket root)")
	uploadCmd.Flags().String("upload-id", "", "Upload ID (or give the upload's URL)")
	uploadCmd.Flags().Bool("show-savings", true, "Show compression savings")

	// Budget subcommand
	// Budget subcommand - replaced with comprehensive project budget management
	// The NewBudgetCmd() provides full budget management with:
	// - status: Show budget status for a project
	// - set: Set cost budget and volume quota for a project
	// - list: List all configured project budgets
	// - remove: Remove project budget configuration
	budgetCmd := NewBudgetCmd()
	// #2213: no budget subcommand reads cost's --region (reconcile has its
	// own), so `cost budget list --region nowhere-9` took it and ignored it.
	refuseInheritedRegion(budgetCmd)

	// Pricing subcommand
	pricingCmd := &cobra.Command{
		Use:   "pricing",
		Args:  cobra.NoArgs,
		Short: "Show current AWS pricing",
		Long: `Display current AWS S3 pricing for your region.

Shows pricing for:
- Storage (per GB per month) for all storage classes
- Request costs (PUT, GET, etc.)
- Data transfer costs

Examples:
  # Show pricing for default region
  cargoship cost pricing

  # Show pricing for specific region
  cargoship cost pricing --region eu-west-1

  # Pricing as JSON
  cargoship cost pricing --json
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPricing(cmd.Context(), resolveRegion(cmd.Context(), region), jsonOutput)
		},
	}

	// Report subcommand
	reportCmd := &cobra.Command{
		Use:   "report",
		Args:  cobra.NoArgs,
		Short: "Generate cost report",
		Long: `Generate detailed cost report for a time period or compliance report.

Standard mode (default):
  Shows total costs, breakdown by service/region, trends, and recommendations.

Compliance mode (--format compliance):
  Generates an NSF or NIH data-management compliance report for a specific
  budget/project, including data provenance, reproducibility info, and DMP.

Examples:
  # Monthly report
  cargoship cost report --period month

  # Export report to file
  cargoship cost report --period month --output report.json

  # NSF compliance report
  cargoship cost report --budget my-project-id --grant NSF-2024-12345 --format compliance

  # NIH compliance report (text)
  cargoship cost report --budget my-project-id --grant R01-GM123456 --format compliance --agency NIH --text
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			budgetFlag, _ := cmd.Flags().GetString("budget")
			grantFlag, _ := cmd.Flags().GetString("grant")
			agencyFlag, _ := cmd.Flags().GetString("agency")
			textFlag, _ := cmd.Flags().GetBool("text")
			formatFlag, _ := cmd.Flags().GetString("format")
			// #1464: each report reads its own flags; one given to the other
			// report was ignored.
			if formatFlag == "compliance" || budgetFlag != "" {
				if err := flagsApplyOnly(cmd, "to the standard report, not a compliance report", "period"); err != nil {
					return err
				}
			} else if err := flagsApplyOnly(cmd, "to a compliance report (--format compliance)",
				// #2893: --text=false asks for nothing, so it isn't refused (#2708).
				append(askingFlags(cmd, "text"), "grant", "agency")...); err != nil {
				return err
			}

			// #1331: an unsupported value used to run the default instead (an NSF
			// report for --agency DOE, the standard report for --format csv).
			if formatFlag != "" && formatFlag != "compliance" {
				return fmt.Errorf("%w: --format must be compliance (or omitted for the standard report), got %q", ErrUsage, formatFlag)
			}
			if a := strings.ToUpper(agencyFlag); a != "NSF" && a != "NIH" {
				return fmt.Errorf("%w: --agency must be NSF or NIH, got %q", ErrUsage, agencyFlag)
			}
			// #1463: found once the cost records had loaded, and exited 1.
			if err := cost.ValidateReportPeriod(reportPeriod); err != nil {
				return fmt.Errorf("%w: --period: %w", ErrUsage, err)
			}

			if formatFlag == "compliance" || budgetFlag != "" {
				// #1651: the report was JSON, and --text was dropped.
				if textFlag && jsonOutput {
					return fmt.Errorf("%w: --text and --json both set the compliance report's format "+
						"(--text renders it as text; JSON is the default): pass one", ErrUsage)
				}
				return runComplianceReport(cmd.Context(), resolveRegion(cmd.Context(), region), budgetFlag, grantFlag, agencyFlag, outputFile, jsonOutput || !textFlag)
			}
			return runReport(cmd.Context(), resolveRegion(cmd.Context(), region), reportPeriod, outputFile, jsonOutput)
		},
	}
	reportCmd.Flags().StringVar(&reportPeriod, "period", "month", "Report period (today, week, month, last_month)")
	reportCmd.Flags().StringVar(&outputFile, "output", "", "Output file path (default: stdout)")
	reportCmd.Flags().String("budget", "", "Budget/project ID for compliance report")
	reportCmd.Flags().String("grant", "", "Grant/award number (e.g., NSF-2024-12345, R01-GM123456)")
	reportCmd.Flags().String("agency", "NSF", "Funding agency for compliance report (NSF or NIH)")
	reportCmd.Flags().String("format", "", "Output format: compliance (enables compliance report mode)")
	reportCmd.Flags().Bool("text", false, "Render compliance report as human-readable text (default: JSON)")

	// Projects subcommand (Issue #147 Phase 2)
	projectsCmd := &cobra.Command{
		Use:   "projects",
		Args:  cobra.NoArgs,
		Short: "List all projects with cost records",
		Long: `List all projects (manifest upload IDs) that have associated cost records.

Projects are identified by their manifest upload IDs (e.g., 20261201-a1b2c3d4e5f60718).
Each upload to S3 creates a unique project that can be tracked separately.

Examples:
  # List all projects
  cargoship cost projects

  # List projects as JSON
  cargoship cost projects --json
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runProjectsList(cmd.Context(), resolveRegion(cmd.Context(), region), jsonOutput)
		},
	}

	// Project subcommand (Issue #147 Phase 2)
	projectCmd := &cobra.Command{
		Use:   "project PROJECT_ID",
		Short: "Show costs for a specific project",
		Long: `Show detailed cost information for a specific project (manifest upload ID).

Displays:
- Total costs and savings for the project
- Total files and data size uploaded
- Cost breakdown by region and storage class
- First and last upload timestamps
- Average cost per GB

Examples:
  # Show costs for specific project
  cargoship cost project 20261201-a1b2c3d4e5f60718

  # Show project costs for specific period
  cargoship cost project 20261201-a1b2c3d4e5f60718 --period month

  # Project costs as JSON
  cargoship cost project 20261201-a1b2c3d4e5f60718 --json
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if projectPeriod != "all" {
				if err := cost.ValidateReportPeriod(projectPeriod); err != nil { // #1463
					return fmt.Errorf("%w: --period: %w", ErrUsage, err)
				}
			}
			return runProjectSummary(cmd.Context(), resolveRegion(cmd.Context(), region), args[0], projectPeriod, jsonOutput)
		},
	}
	projectCmd.Flags().StringVar(&projectPeriod, "period", "all", "Report period (all, today, week, month, last_month)")

	// Forecast subcommand (Issue #147 Phase 6)
	forecastCmd := &cobra.Command{
		Use:   "forecast [PROJECT_ID]",
		Short: "Generate cost forecasts with ML-based projections",
		Long: `Generate cost forecasts using multiple forecasting models.

Predicts future costs based on historical spending patterns using:
- Linear regression (best for stable/trending patterns)
- Exponential smoothing (for seasonal patterns)
- Moving average (for smoothing volatility)
- Ensemble model (combines all models)

Displays:
- Predicted costs at 7, 14, 30, 60, 90 days
- Confidence intervals (90%, 95%, 99%)
- Model accuracy metrics (R², MAE, RMSE)
- Daily cost forecasts

Examples:
  # Generate forecast for all projects (global)
  cargoship cost forecast

  # Generate forecast for specific project
  cargoship cost forecast 20261201-a1b2c3d4e5f60718

  # Forecast with specific model
  cargoship cost forecast --model linear

  # Forecast as JSON
  cargoship cost forecast --json
`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID := ""
			if len(args) > 0 {
				projectID = args[0]
			}
			model, _ := cmd.Flags().GetString("model")
			days, _ := cmd.Flags().GetInt("days")
			return runForecast(cmd.Context(), resolveRegion(cmd.Context(), region), projectID, model, days, jsonOutput)
		},
	}
	forecastCmd.Flags().String("model", "linear", "Forecasting model (linear, exponential, moving_average, ensemble)")
	forecastCmd.Flags().Int("days", 90, "Number of days to forecast (7-90)")

	// Burnrate subcommand (Issue #147 Phase 6)
	burnrateCmd := &cobra.Command{
		Use:   "burnrate [PROJECT_ID]",
		Short: "Analyze burn rate with trend detection",
		Long: `Analyze current and historical burn rates with trend detection.

Provides detailed burn rate metrics:
- Current rates (daily, weekly, monthly)
- Historical statistics (average, min, max, std dev, volatility)
- Trend detection (increasing/decreasing/stable) with strength
- Acceleration rate (change in burn rate per day)
- Predicted future burn rates (30/60/90 days)
- Confidence intervals for predictions

Examples:
  # Analyze burn rate for all projects (global)
  cargoship cost burnrate

  # Analyze burn rate for specific project
  cargoship cost burnrate 20261201-a1b2c3d4e5f60718

  # Analyze last 60 days
  cargoship cost burnrate --days 60

  # Burn rate as JSON
  cargoship cost burnrate --json
`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID := ""
			if len(args) > 0 {
				projectID = args[0]
			}
			days, _ := cmd.Flags().GetInt("days")
			return runBurnrate(cmd.Context(), resolveRegion(cmd.Context(), region), projectID, days, jsonOutput)
		},
	}
	burnrateCmd.Flags().Int("days", 90, "Number of days of historical data to analyze (7-365)")

	// Exhaustion subcommand (Issue #147 Phase 6)
	exhaustionCmd := &cobra.Command{
		Use:   "exhaustion [PROJECT_ID] --budget AMOUNT",
		Short: "Predict when budget will be exhausted",
		Long: `Predict when a budget will be exhausted based on current spending patterns.

Calculates:
- The date a 90-day linear forecast's spend reaches the budget
- Days until exhaustion
- The probability the budget has run out by that date, or by day 90 when the
  forecast stays within it, from the forecast's 95% interval. The forecast
  reaches the budget on that date, so the probability then is at least 50%.
- Budget usage forecast with confidence bounds

Forecasting is experimental: the forecast, and so the probability, assume
spend keeps to the line fitted to its history. Treat them as a rough guide.

Handles edge cases:
- Budget already exhausted (today)
- Budget never exhausts within 90 days
- High/low confidence scenarios

Examples:
  # Predict exhaustion for $1000 budget (global)
  cargoship cost exhaustion --budget 1000

  # Predict for specific project
  cargoship cost exhaustion 20261201-a1b2c3d4e5f60718 --budget 500

  # Include current spending
  cargoship cost exhaustion --budget 1000 --spent 400

  # What if nothing were spent yet (--spent 0 is a spend of 0)
  cargoship cost exhaustion --budget 1000 --spent 0

  # Exhaustion prediction as JSON
  cargoship cost exhaustion --budget 1000 --json
`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID := ""
			if len(args) > 0 {
				projectID = args[0]
			}
			budget, _ := cmd.Flags().GetFloat64("budget")
			spent, _ := cmd.Flags().GetFloat64("spent")
			// #1348. #1651: an infinite or NaN one was taken too, and so was a
			// negative --spent.
			if !(budget > 0) || math.IsInf(budget, 1) {
				return fmt.Errorf("%w: --budget is required and must be > 0, got %v", ErrUsage, budget)
			}
			if !(spent >= 0) || math.IsInf(spent, 1) {
				return fmt.Errorf("%w: --spent must be 0 or more (not given: from the cost records), got %v", ErrUsage, spent)
			}
			// #2958: a --spent of 0 is a spend of 0; only one not given is the
			// cost records' total.
			return runExhaustion(cmd.Context(), resolveRegion(cmd.Context(), region), projectID, budget, spent,
				cmd.Flags().Changed("spent"), jsonOutput)
		},
	}
	exhaustionCmd.Flags().Float64("budget", 0, "Total budget amount (required)")
	exhaustionCmd.Flags().Float64("spent", 0, "Amount already spent; 0 is a spend of 0 (not given: the cost records' total, for PROJECT_ID or, with none, this month)")
	_ = exhaustionCmd.MarkFlagRequired("budget")

	// Benchmark Compare subcommand (Issue #165)
	benchmarkCmd := &cobra.Command{
		Use:   "benchmark-compare",
		Args:  cobra.NoArgs,
		Short: "Compare CargoShip costs vs competitors for benchmarking",
		Long: `Calculate and compare costs for benchmark scenarios.

Models what CargoShip's packing changes against a tool that stores one object
per file:
- Compression, at the --compression-ratio you give it
- Chunking: one PUT per chunk instead of one per file
- The storage class you choose (--storage-class)
- Deduplication, at the --dedup-ratio you give it

The ratios are your inputs, not measurements: measure them on a sample of your
data. Prices are AWS's (the Price List, else CargoShip's built-in table), less
any contract pricing set under cost_control.pricing.

Output format is JSON for easy integration with benchmark scripts. --chart
prints text charts instead, so it can't go with --json (exit 2).

Examples:
  # Compare CargoShip (3:1 compression) vs competitor (no compression)
  cargoship cost benchmark-compare --size-gb 100 --files 10000 \
    --compression-ratio 3.0 --storage-class GLACIER

  # Compare with deduplication
  cargoship cost benchmark-compare --size-gb 100 --files 10000 \
    --compression-ratio 2.0 --dedup-ratio 2.0

  # Competitor cost only
  cargoship cost benchmark-compare --tool s5cmd --size-gb 100 --files 10000
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			tool, _ := cmd.Flags().GetString("tool")
			sizeGB, _ := cmd.Flags().GetFloat64("size-gb")
			fileCount, _ := cmd.Flags().GetInt64("files")
			compressionRatio, _ := cmd.Flags().GetFloat64("compression-ratio")
			dedupRatio, _ := cmd.Flags().GetFloat64("dedup-ratio")
			storageClassStr, _ := cmd.Flags().GetString("storage-class")
			showChart, _ := cmd.Flags().GetBool("chart")
			// #1649: --chart prints text charts instead of the document, so
			// with --json stdout wasn't JSON.
			if showChart && jsonOutput {
				return fmt.Errorf("%w: --chart draws text charts and --json asks for the JSON document; pass one (the document is the default output)", ErrUsage)
			}

			// Parse storage class
			storageClass, err := parseStorageClass(storageClassStr)
			if err != nil {
				return fmt.Errorf("%w: invalid --storage-class: %w", ErrUsage, err) // #1348
			}
			// #1651: none was checked, so a negative size or count was priced,
			// a ratio of 0 divided by it, and NaN failed in the JSON encoder.
			for _, v := range []struct {
				flag  string
				value float64
			}{{"size-gb", sizeGB}, {"compression-ratio", compressionRatio}, {"dedup-ratio", dedupRatio}} {
				if !(v.value > 0) || math.IsInf(v.value, 1) {
					return fmt.Errorf("%w: --%s must be above 0, got %v", ErrUsage, v.flag, v.value)
				}
			}
			if fileCount < 1 {
				return fmt.Errorf("%w: --files must be 1 or more, got %d", ErrUsage, fileCount)
			}

			return runBenchmarkCompare(cmd.Context(), resolveRegion(cmd.Context(), region), tool, sizeGB, fileCount,
				compressionRatio, dedupRatio, storageClass, showChart)
		},
	}
	benchmarkCmd.Flags().String("tool", "", "Tool name (s5cmd, rclone, aws-cli, cargoship)")
	benchmarkCmd.Flags().Float64("size-gb", 0, "Data size in GB (required)")
	benchmarkCmd.Flags().Int64("files", 0, "Number of files (required)")
	benchmarkCmd.Flags().Float64("compression-ratio", 1.0, "Compression ratio (e.g., 3.0 for 3:1)")
	benchmarkCmd.Flags().Float64("dedup-ratio", 1.0, "Deduplication ratio (e.g., 2.0 for 2:1)")
	benchmarkCmd.Flags().String("storage-class", "STANDARD", "Storage class")
	benchmarkCmd.Flags().Bool("chart", false, "Display ASCII cost comparison charts")
	_ = benchmarkCmd.MarkFlagRequired("size-gb")
	_ = benchmarkCmd.MarkFlagRequired("files")

	// Summary subcommand — DVC stage / git-commit cost aggregation (Issue #186)
	summaryCmd := &cobra.Command{
		Use:   "summary",
		Args:  cobra.NoArgs,
		Short: "Summarize costs by DVC stage or git commit",
		Long: `Aggregate recorded costs by DVC pipeline stage or git commit.

Requires cost records that were tagged with DVC provenance information
(populated automatically when --dvc-stage is passed to 'cargoship upload').

Examples:
  # Summarise costs for a specific DVC stage
  cargoship cost summary --by-dvc-stage preprocess

  # List all records for a git commit
  cargoship cost summary --git-commit abc1234
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			dvcStageFlag, _ := cmd.Flags().GetString("by-dvc-stage")
			gitCommitFlag, _ := cmd.Flags().GetString("git-commit")

			if dvcStageFlag == "" && gitCommitFlag == "" {
				return fmt.Errorf("%w: one of --by-dvc-stage or --git-commit is required", ErrUsage) // #1348
			}
			if dvcStageFlag != "" && gitCommitFlag != "" {
				return fmt.Errorf("%w: --by-dvc-stage and --git-commit are mutually exclusive", ErrUsage) // #1348
			}

			return runCostSummary(cmd.Context(), resolveRegion(cmd.Context(), region), dvcStageFlag, gitCommitFlag, jsonOutput)
		},
	}
	summaryCmd.Flags().String("by-dvc-stage", "", "Aggregate costs for this DVC pipeline stage")
	summaryCmd.Flags().String("git-commit", "", "List costs tagged with this git commit SHA")

	// #261: inspect the opt-in per-upload outcome history (the training corpus).
	historyCmd := &cobra.Command{
		Use:   "history",
		Short: "Show the recorded per-upload outcome history",
		Long: `Display the durable per-upload outcome history (metadata only).

This history is opt-in and OFF by default. Enable it with the
CARGOSHIP_UPLOAD_HISTORY environment variable (1, true, or a file path) or the
cost_control.upload_history_location config key. Each successful upload then
appends a metadata-only record — dataset shape, chosen parameters, and measured
outcomes (compression ratio, throughput, cost). No file content, names, or
paths are recorded.

Examples:
  # Show the recorded history
  cargoship cost history

  # As JSON, most recent first
  cargoship cost history --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			limit, _ := cmd.Flags().GetInt("limit")
			if limit < 0 { // #1651: it showed them all, as 0 does
				return fmt.Errorf("%w: --limit must be 0 (all) or more, got %d", ErrUsage, limit)
			}
			return runCostHistory(cmd, limit, jsonOutput)
		},
	}
	historyCmd.Flags().Int("limit", 20, "Maximum number of records to show (0 = all)")
	refuseInheritedRegion(historyCmd) // #2213

	// Add subcommands
	cmd.AddCommand(estimateCmd, uploadCmd, budgetCmd, pricingCmd, reportCmd, projectsCmd, projectCmd, forecastCmd, burnrateCmd, exhaustionCmd, benchmarkCmd, summaryCmd, historyCmd)

	return cmd
}

// refuseInheritedRegion makes c, and each command under it that runs, refuse
// cost's --region as a usage error (#2213): they read no prices and no
// bucket, so `cost history --region bogus-1` exited 0 with the region
// ignored. A command with a --region of its own, as budget reconcile has,
// keeps it: its own flag hides cost's.
func refuseInheritedRegion(c *cobra.Command) {
	for _, sub := range c.Commands() {
		refuseInheritedRegion(sub)
	}
	run := c.RunE
	if run == nil {
		return
	}
	c.RunE = func(cmd *cobra.Command, args []string) error {
		if f := cmd.InheritedFlags().Lookup("region"); f != nil && f.Changed {
			return fmt.Errorf("%w: --region doesn't apply to %s, which reads no prices and no bucket; drop it",
				ErrUsage, cmd.CommandPath())
		}
		return run(cmd, args)
	}
}

// runCostEstimate prints the estimate for storing sizeStr as objects data
// objects, 0 when the count isn't known (#1528).
func runCostEstimate(ctx context.Context, region, sizeStr string, objects int64, storageClassStr, operation string, jsonOutput bool) error {
	// Parse size
	sizeBytes, err := parseSize(sizeStr)
	if err != nil {
		return fmt.Errorf("%w: invalid --size: %w", ErrUsage, err) // #1348
	}
	sizeGB := float64(sizeBytes) / (1024 * 1024 * 1024)

	// Parse storage class
	storageClass, err := parseStorageClass(storageClassStr)
	if err != nil {
		return fmt.Errorf("%w: invalid --storage-class: %w", ErrUsage, err) // #1348
	}

	// Load AWS config
	awsCfg, cargoConfig, err := loadAWSConfigForCost(ctx, region)
	if err != nil {
		return err
	}

	// Create cost manager
	costMgr, err := cost.NewManager(&cargoConfig.CostControl, awsCfg, slog.Default())
	if err != nil {
		return fmt.Errorf("failed to create cost manager: %w", err)
	}

	// Get estimate
	estimate, err := costMgr.EstimateOperationCost(ctx, operation, sizeGB, objects, storageClass, region)
	if err != nil {
		return fmt.Errorf("failed to estimate cost: %w", err)
	}

	// Display results
	if jsonOutput {
		encoder := json.NewEncoder(termsafe.Stdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(estimate)
	}

	// Human-readable output
	_, _ = fmt.Fprintf(rawStdout(), "💰 %s\n", makeHeader("Cost Estimate"))
	// #1443: the size as given, priced uncompressed. Compression isn't
	// modelled (#995), so this no longer claims a 22% compressed size.
	termsafe.Printf("   Size:             %.2f GB\n", sizeGB)
	// #1528: the per-object charges are priced on this count.
	if estimate.ObjectsAssumed {
		termsafe.Printf("   Objects:          %d (assumed: one per 100 MiB; give --objects)\n", estimate.Objects)
	} else {
		termsafe.Printf("   Objects:          %d\n", estimate.Objects)
	}
	termsafe.Printf("   Storage Class:    %s\n", storageClassStr)
	termsafe.Printf("   Region:           %s\n", region)
	termsafe.Printf("   Operation:        %s\n", operation)
	termsafe.Printf("   Currency:         %s\n", estimate.Currency)
	termsafe.Printf("   Prices:           %s\n", priceSourceSummary(estimate.PriceSources)) // #1391
	termsafe.Println()

	// #1391: each line net of the contract pricing, with its list and savings
	// beside it when there is a contract or a saving.
	// #2546: storage and monitoring are paid each month, the upload's
	// requests and transfer once. The total, both, was given as a cost a
	// month; it is the first month's.
	v := newListNetView(cargoConfig.CostControl.Pricing.HasContract(), 4, estimate.TotalCostListNet)
	_, _ = fmt.Fprintf(rawStdout(), "📊 %s\n", makeHeader("Cost Breakdown"))
	termsafe.Printf("   Storage Cost:     %s/month%s\n", v.usd(estimate.StorageCost), v.note(estimate.StorageCostListNet))
	if estimate.MonitoringCostListNet.ListCost > 0 {
		termsafe.Printf("   Monitoring:       %s/month%s\n", v.usd(estimate.MonitoringCostListNet.NetCost), v.note(estimate.MonitoringCostListNet))
	}
	termsafe.Printf("   Request Cost:     %s one-time%s\n", v.usd(estimate.RequestCost), v.note(estimate.RequestCostListNet))
	termsafe.Printf("   Data Transfer:    %s one-time%s\n", v.usd(estimate.DataTransferCost), v.note(estimate.DataTransferCostListNet))
	termsafe.Printf("   ─────────────────────────────\n")
	termsafe.Printf("   Monthly Cost:     %s/month%s\n", v.usd(estimate.MonthlyCost), v.note(estimate.MonthlyCostListNet))
	termsafe.Printf("   One-Time Cost:    %s\n", v.text(estimate.OneTimeCostListNet))
	termsafe.Printf("   First Month:      %s\n", v.text(estimate.TotalCostListNet))
	termsafe.Println()

	if v.always {
		_, _ = fmt.Fprintf(rawStdout(), "🎁 %s\n", makeHeader("Contract Pricing, First Month"))
		termsafe.Printf("   List Cost:        $%.4f\n", estimate.TotalCostListNet.ListCost)
		termsafe.Printf("   Savings:          $%.4f\n", estimate.TotalCostListNet.Savings)
		termsafe.Printf("   Net Cost:         $%.4f\n", estimate.TotalCostListNet.NetCost)
		termsafe.Print(discountsLine("   ", estimate.DiscountsApplied))
		termsafe.Println("   Budgets are enforced on net prices: the budget gate charges the storage to the end of the budget's window, and the requests once.")
		termsafe.Println()
	}

	return nil
}

func runPricing(ctx context.Context, region string, jsonOutput bool) error {
	// Load AWS config
	awsCfg, cargoConfig, err := loadAWSConfigForCost(ctx, region)
	if err != nil {
		return err
	}

	// Create cost manager
	costMgr, err := cost.NewManager(&cargoConfig.CostControl, awsCfg, slog.Default())
	if err != nil {
		return fmt.Errorf("failed to create cost manager: %w", err)
	}

	// Get pricing
	pricing, err := costMgr.GetCurrentPricing(ctx, region)
	if err != nil {
		return fmt.Errorf("failed to get pricing: %w", err)
	}

	// Display results
	if jsonOutput {
		encoder := json.NewEncoder(termsafe.Stdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(pricing)
	}

	// Human-readable output
	_, _ = fmt.Fprintf(rawStdout(), "💵 %s - %s\n", makeHeader("Current AWS Pricing"), termsafe.String(region))
	termsafe.Printf("   Currency:         %s\n", pricing["currency"])
	termsafe.Printf("   Source:           %s\n", pricing["source"])
	if v, ok := pricing["fallback_table_verified_on"].(string); ok {
		termsafe.Printf("   Built-in table:   verified %s (%d days old)\n", v, pricingfallback.AgeDays(time.Now())) // #1391
	}
	termsafe.Printf("   Last Updated:     %s\n", pricing["last_updated"])
	termsafe.Println()

	// #1391: with contract pricing, each list price's net beside it.
	net := func(group, key string) string {
		if n, ok := pricing[group+"_net"].(map[string]float64); ok {
			return fmt.Sprintf("  net $%.6f", n[key])
		}
		return ""
	}
	if storage, ok := pricing["storage_per_gb_month"].(map[string]float64); ok {
		_, _ = fmt.Fprintf(rawStdout(), "📦 %s\n", makeHeader("Storage Pricing (per GB per month)"))
		for class, price := range storage {
			termsafe.Printf("   %-25s $%.6f%s%s\n", class, price, net("storage_per_gb_month", class), pricingRowSource(pricing, "storage_per_gb_month", class))
		}
		termsafe.Println()
	}

	if requests, ok := pricing["requests"].(map[string]float64); ok {
		_, _ = fmt.Fprintf(rawStdout(), "🔄 %s\n", makeHeader("Request Pricing"))
		for reqType, price := range requests {
			termsafe.Printf("   %-25s $%.6f%s%s\n", reqType, price, net("requests", reqType), pricingRowSource(pricing, "requests", reqType))
		}
		termsafe.Println()
	}
	if names, ok := pricing["discounts_applied"].([]string); ok {
		termsafe.Print(discountsLine("   ", names))
		termsafe.Println("   Prices are AWS's list prices; net is after your cost_control.pricing.")
		termsafe.Println()
	}

	return nil
}

// pricingRowSource labels one row of `cost pricing`'s table with where its
// price came from, when the prices came from more than one source (#1300).
// It is empty otherwise: the Source line already says it.
func pricingRowSource(pricing map[string]interface{}, group, key string) string {
	if pricing["source"] != "mixed" {
		return ""
	}
	sources, _ := pricing["price_sources"].(map[string]map[string]string)
	if src := sources[group][key]; src != "" {
		return "  (" + src + ")"
	}
	return ""
}

func runReport(ctx context.Context, region, period, outputFile string, jsonOutput bool) error {
	// Load AWS config
	awsCfg, cargoConfig, err := loadAWSConfigForCost(ctx, region)
	if err != nil {
		return err
	}

	// Create cost manager
	costMgr, err := newSpendManager(ctx, cargoConfig, awsCfg, slog.Default())
	if err != nil {
		return fmt.Errorf("failed to create cost manager: %w", err)
	}

	// Generate report
	summary, err := costMgr.GenerateCostReport(ctx, period)
	if err != nil {
		return fmt.Errorf("failed to generate report: %w", err)
	}

	// Export to file if specified
	if outputFile != "" {
		format := "json"
		if strings.HasSuffix(outputFile, ".csv") {
			format = "csv"
		}
		return costMgr.ExportCostReport(ctx, summary, format, outputFile)
	}

	// Display results
	if jsonOutput {
		encoder := json.NewEncoder(termsafe.Stdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(summary)
	}

	// Human-readable output. #1391: costs are net of the contract pricing,
	// with list and savings beside them when there are any.
	v := newListNetView(cargoConfig.CostControl.Pricing.HasContract(), 2, summary.TotalCostListNet)
	_, _ = fmt.Fprintf(rawStdout(), "📈 %s - %s\n", makeHeader("Cost Report"), termsafe.String(summary.Period))
	termsafe.Printf("   Total Cost:       $%.2f %s%s\n", summary.TotalCost, summary.Currency, v.note(summary.TotalCostListNet))
	termsafe.Printf("   Total Savings:    $%.2f %s\n", summary.TotalSavings, summary.Currency)
	termsafe.Print(discountsLine("   ", summary.DiscountsApplied))
	termsafe.Println()

	if len(summary.ByService) > 0 {
		_, _ = fmt.Fprintf(rawStdout(), "🔧 %s\n", makeHeader("By Service"))
		for service, cost := range summary.ByService {
			termsafe.Printf("   %-20s $%.2f%s\n", service, cost, v.note(summary.ByServiceListNet[service]))
		}
		termsafe.Println()
	}

	if len(summary.ByRegion) > 0 {
		_, _ = fmt.Fprintf(rawStdout(), "🌍 %s\n", makeHeader("By Region"))
		for reg, cost := range summary.ByRegion {
			termsafe.Printf("   %-20s $%.2f%s\n", reg, cost, v.note(summary.ByRegionListNet[reg]))
		}
		termsafe.Println()
	}

	_, _ = fmt.Fprintf(rawStdout(), "📊 %s\n", makeHeader("Trends"))
	termsafe.Printf("   Daily Average:       $%.2f\n", summary.Trends.DailyAverage)
	termsafe.Printf("   Weekly Average:      $%.2f\n", summary.Trends.WeeklyAverage)
	termsafe.Printf("   Monthly Projection:  $%.2f\n", summary.Trends.MonthlyProjection)
	termsafe.Printf("   Cost per GB:         $%.4f\n", summary.Trends.CostPerGB)
	termsafe.Println()

	if len(summary.Recommendations) > 0 {
		_, _ = fmt.Fprintf(rawStdout(), "💡 %s\n", makeHeader("Recommendations"))
		for _, rec := range summary.Recommendations {
			priority := strings.ToUpper(rec.Priority)
			termsafe.Printf("   [%s] %s\n", priority, rec.Description)
			termsafe.Printf("        Potential Saving: $%.2f\n", rec.PotentialSaving)
		}
		termsafe.Println()
	}

	return nil
}

// Helper functions

// loadAWSConfigForCost loads the AWS config for a cost command, with region
// the --region flag ("" for none), and the cost settings priced in the region
// it resolved.
//
// #1461: it loaded the built-in default profile and region, us-east-1, so the
// config file's aws.profile and aws.region, and AWS_REGION, were ignored, and
// an s3:// budget store was read under another identity than the budget gates
// use. Both now resolve as for every other command (#989).
func loadAWSConfigForCost(ctx context.Context, region string) (aws.Config, *cargoconfig.AWSConfig, error) {
	// The defaults and the config file's cost_control pricing (#1391).
	cargoConfig := costConfig()

	awsCfg, err := loadAWSConfig(ctx, region, "")
	if err != nil {
		return aws.Config{}, nil, fmt.Errorf("failed to load AWS config: %w", err)
	}
	cargoConfig.Region = awsCfg.Region

	return awsCfg, cargoConfig, nil
}

// parseSize is sizeStr in bytes: a number and a unit of B, KB, MB, GB or TB,
// each 1024 of the one before, or no unit for bytes. #2881: a size of zero
// or less, NaN or Inf was taken, and priced as a negative or undefined cost,
// exit 0; so was one over what an int64 holds, its conversion undefined.
// Each is refused, as is a size under one byte.
func parseSize(sizeStr string) (int64, error) {
	given := strings.TrimSpace(sizeStr)
	sizeStr = strings.ToUpper(given)

	var multiplier int64 = 1
	var numStr string

	if strings.HasSuffix(sizeStr, "TB") {
		multiplier = 1024 * 1024 * 1024 * 1024
		numStr = strings.TrimSuffix(sizeStr, "TB")
	} else if strings.HasSuffix(sizeStr, "GB") {
		multiplier = 1024 * 1024 * 1024
		numStr = strings.TrimSuffix(sizeStr, "GB")
	} else if strings.HasSuffix(sizeStr, "MB") {
		multiplier = 1024 * 1024
		numStr = strings.TrimSuffix(sizeStr, "MB")
	} else if strings.HasSuffix(sizeStr, "KB") {
		multiplier = 1024
		numStr = strings.TrimSuffix(sizeStr, "KB")
	} else if strings.HasSuffix(sizeStr, "B") {
		multiplier = 1
		numStr = strings.TrimSuffix(sizeStr, "B")
	} else {
		numStr = sizeStr
	}

	num, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return 0, err
	}

	// int64OverflowBytes is 2^63, the first float64 an int64 doesn't hold.
	const int64OverflowBytes = float64(1 << 63)
	switch bytes := num * float64(multiplier); {
	case math.IsNaN(num) || math.IsInf(num, 0):
		return 0, fmt.Errorf("%q is not a finite number; give a size such as 100GB", given)
	case num <= 0:
		return 0, fmt.Errorf("%q is zero or less; give a size above zero, such as 100GB", given)
	case bytes < 1:
		return 0, fmt.Errorf("%q is less than one byte", given)
	case bytes >= int64OverflowBytes:
		return 0, fmt.Errorf("%q is more than %d bytes, the largest size", given, int64(math.MaxInt64))
	default:
		return int64(bytes), nil
	}
}

func parseStorageClass(class string) (cargoconfig.StorageClass, error) {
	switch strings.ToUpper(class) {
	case "STANDARD":
		return cargoconfig.StorageClassStandard, nil
	case "STANDARD_IA":
		return cargoconfig.StorageClassStandardIA, nil
	case "ONEZONE_IA":
		return cargoconfig.StorageClassOneZoneIA, nil
	case "INTELLIGENT_TIERING":
		return cargoconfig.StorageClassIntelligentTiering, nil
	case "GLACIER":
		return cargoconfig.StorageClassGlacier, nil
	case "GLACIER_IR": // #1348: a valid class (#995) that this refused
		return cargoconfig.StorageClassGlacierIR, nil
	case "DEEP_ARCHIVE":
		return cargoconfig.StorageClassDeepArchive, nil
	default:
		return "", fmt.Errorf("unknown storage class: %s", class)
	}
}

func runCostUpload(ctx context.Context, stderr io.Writer, region, bucket, prefix, uploadID string, showSavings, jsonOutput bool) error {
	// Download manifest from S3
	awsCfg, err := loadAWSConfig(ctx, region, bucket)
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	s3Client := newS3Client(awsCfg)
	kmsClient := newKMSClient(awsCfg, s3Client, bucket)

	// Download manifest (decryption-aware: handles --encrypt-manifest uploads, #479).
	m, err := manifest.DownloadFromS3WithDecryption(ctx, s3Client, kmsClient, bucket, prefix, uploadID)
	if err != nil {
		return manifestReadError(err) // #2392: once
	}

	// Calculate total stored size. Direct uploads (len(Chunks)==0) have no
	// shards; each file is stored as its own object, uncompressed, so the stored
	// size is the sum of file sizes (#487 — otherwise cost showed $0).
	// #2686: otherwise of the chunks m names, as list reports it (#2679).
	var totalCompressedSize int64
	if len(m.Chunks) == 0 {
		for i := range m.Files {
			if !m.Files[i].IsDuplicate {
				totalCompressedSize += m.Files[i].Size
			}
		}
	} else {
		totalCompressedSize = compressedSizeOf(m, false)
	}

	// Calculate storage duration
	now := time.Now()
	durationDays := now.Sub(m.CreatedAt).Hours() / 24
	durationMonths := durationDays / 30.0

	// #1443: each object priced in the class it is stored in, from the one
	// table (#237) or live, net of the contract pricing. It was all STANDARD
	// at $0.023, a price of this command's own.
	calc := commandCalculator(ctx, stderr, awsCfg.Region)
	stored, err := storedObjectsByClass(ctx, s3Client, bucket, manifest.OwnObjectKeys(m, prefix),
		manifest.NewObjectKeys(m, prefix).Alternates)
	if err != nil {
		return err
	}
	if stored.missing > 0 {
		_, _ = fmt.Fprintf(stderr, "⚠️  %d of the upload's %d data objects weren't found; they aren't priced\n",
			stored.missing, stored.missing+stored.objects())
	}
	monthlyListNet, storedGB := stored.monthlyCost(ctx, calc)
	compressedSizeGB := float64(totalCompressedSize) / (1024 * 1024 * 1024)
	uncompressedSizeGB := float64(m.TotalBytes) / (1024 * 1024 * 1024)

	monthlyCost := monthlyListNet.NetCost
	totalSpent := monthlyCost * durationMonths

	// Calculate compression savings, at the stored objects' average price.
	var pricePerGBMonth float64
	if storedGB > 0 {
		pricePerGBMonth = monthlyCost / storedGB
	}
	uncompressedCost := uncompressedSizeGB * pricePerGBMonth
	savingsPerMonth := uncompressedCost - monthlyCost
	var savingsPercent, effectiveCostPerGB float64
	if uncompressedCost > 0 { // NaN doesn't encode as JSON
		savingsPercent = (savingsPerMonth / uncompressedCost) * 100
	}
	if uncompressedSizeGB > 0 {
		effectiveCostPerGB = monthlyCost / uncompressedSizeGB
	}
	// #1447: the ratio the upload achieved, not a pre-v0.51.0 placeholder.
	// Without chunk sizes to work it out from, the files are stored as they are.
	ratio, ok := m.AchievedCompressionRatio()
	if !ok {
		ratio = 1.0
	}

	if jsonOutput {
		output := map[string]interface{}{
			"upload_id":             m.UploadID,
			"region":                m.Region,
			"created_at":            m.CreatedAt,
			"duration_days":         durationDays,
			"uncompressed_size_gb":  uncompressedSizeGB,
			"compressed_size_gb":    compressedSizeGB,
			"compression_ratio":     ratio,
			"monthly_cost":          monthlyCost,
			"monthly_cost_list_net": monthlyListNet,
			"stored_gb_by_class":    stored.gbByClass(),
			"missing_objects":       stored.missing,
			"price_sources":         calc.PriceSources(),
			"discounts_applied":     calc.DiscountsApplied(),
			"total_spent":           totalSpent,
			"uncompressed_cost":     uncompressedCost,
			"savings_per_month":     savingsPerMonth,
			"savings_percent":       savingsPercent,
			"effective_cost_per_gb": effectiveCostPerGB,
		}
		jsonBytes, err := json.MarshalIndent(output, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal JSON: %w", err)
		}
		termsafe.Println(string(jsonBytes))
		return nil
	}

	// Human-readable output
	_, _ = fmt.Fprintf(rawStdout(), "%s\n", makeHeader("📦 Upload Cost Analysis"))
	termsafe.Printf("   Upload ID:           %s\n", m.UploadID)
	termsafe.Printf("   Region:              %s\n", m.Region)
	termsafe.Printf("   Created:             %s\n", m.CreatedAt.Format("2006-01-02"))
	termsafe.Printf("   Duration:            %.0f days\n", durationDays)
	termsafe.Println()

	_, _ = fmt.Fprintf(rawStdout(), "%s\n", makeHeader("💰 Storage Costs"))
	for _, class := range stored.classes() {
		termsafe.Printf("   %-20s %d object(s), %.4f GB\n", string(class)+":", stored.byClass[class].objects,
			float64(stored.byClass[class].bytes)/(1024*1024*1024))
	}
	termsafe.Printf("   Prices:              %s\n", priceSourceSummary(calc.PriceSources()))
	v := newListNetView(contractConfigured(), 2, monthlyListNet)
	termsafe.Printf("   Monthly Cost:        %s/month%s\n", v.usd(monthlyCost), v.note(monthlyListNet))
	termsafe.Printf("   Total Spent:         $%.2f (%.0f days)\n", totalSpent, durationDays)
	termsafe.Println()

	if showSavings {
		_, _ = fmt.Fprintf(rawStdout(), "%s\n", makeHeader("🗜️  Compression Savings"))
		termsafe.Printf("   Actual Data:         %.2f GB\n", uncompressedSizeGB)
		termsafe.Printf("   Stored As:           %.2f GB (%.1f%% of original)\n",
			compressedSizeGB, ratio*100)
		termsafe.Printf("   Uncompressed Cost:   $%.2f/month (if stored uncompressed)\n", uncompressedCost)
		// #2503: the rule analyze's is (#2488). Data larger stored than the
		// original, as incompressible data is with its framing, is an
		// increase, and says the data grew; it was a negative "reduction".
		switch note, increase := costs.CostChange(uncompressedCost, monthlyCost, false); {
		case increase:
			termsafe.Printf("   Savings:             none: the data is larger stored than the original %s\n", note)
		case note == "":
			termsafe.Printf("   Savings:             $0.00/month\n")
		default:
			termsafe.Printf("   Savings:             $%.2f/month %s\n", savingsPerMonth, note)
		}
		termsafe.Printf("   Effective Cost:      $%.5f/GB (vs $%.5f/GB as stored)\n",
			effectiveCostPerGB, pricePerGBMonth)
		termsafe.Println()
	}

	return nil
}

// storedClasses is an upload's data objects, by the class each is stored in.
type storedClasses struct {
	byClass map[cargoconfig.StorageClass]*classObjects
	// missing counts the objects HeadObject didn't find.
	missing int
}

// classObjects is the objects stored in one class, and their bytes.
type classObjects struct {
	objects int
	bytes   int64
}

// objectHeader is the S3 call storedObjectsByClass makes.
type objectHeader interface {
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
}

// storedObjectsByClass reads the class and size of each of keys in bucket
// with HeadObject (#1443): the manifest doesn't record the class, and under
// --auto-tier each object has its own. An object S3 reports no class for is
// STANDARD. An object not at its key is looked for at alts' keys for it, as
// restore reads it (headStoredObject, #1637); alts may be nil. A key not
// found is counted in missing.
func storedObjectsByClass(ctx context.Context, client objectHeader, bucket string, keys []string, alts func(key string) []string) (storedClasses, error) {
	s := storedClasses{byClass: map[cargoconfig.StorageClass]*classObjects{}}
	for _, key := range keys {
		var others []string
		if alts != nil {
			others = alts(key)
		}
		out, err := headStoredObject(ctx, client, bucket, key, others)
		if err != nil {
			if manifest.IsNotFound(err) {
				s.missing++
				continue
			}
			return storedClasses{}, fmt.Errorf("head s3://%s/%s: %w", bucket, key, err)
		}
		class := cargoconfig.StorageClass(out.StorageClass)
		if class == "" {
			class = cargoconfig.StorageClassStandard
		}
		c := s.byClass[class]
		if c == nil {
			c = &classObjects{}
			s.byClass[class] = c
		}
		c.objects++
		c.bytes += aws.ToInt64(out.ContentLength)
	}
	return s, nil
}

// objects is how many objects s holds.
func (s storedClasses) objects() int {
	n := 0
	for _, c := range s.byClass {
		n += c.objects
	}
	return n
}

// classes is s's classes, sorted.
func (s storedClasses) classes() []cargoconfig.StorageClass {
	return slices.Sorted(maps.Keys(s.byClass))
}

// gbByClass is the GB stored in each class.
func (s storedClasses) gbByClass() map[string]float64 {
	out := make(map[string]float64, len(s.byClass))
	for class, c := range s.byClass {
		out[string(class)] = float64(c.bytes) / (1024 * 1024 * 1024)
	}
	return out
}

// monthlyCost is a month of s's storage priced by calc, at list and net, each
// class's objects billed as S3 bills them (at least the class's minimum size;
// GLACIER's and DEEP_ARCHIVE's 40 KB overhead on every object, #1445), and the
// GB stored.
func (s storedClasses) monthlyCost(ctx context.Context, calc *costs.Calculator) (pricingpkg.Amount, float64) {
	var total pricingpkg.Amount
	var storedGB float64
	for _, class := range s.classes() {
		c := s.byClass[class]
		sizeGB := float64(c.bytes) / (1024 * 1024 * 1024)
		total = total.Plus(calc.BilledStorage(ctx, class, c.objects, sizeGB, float64(c.bytes)/1024/float64(c.objects)))
		storedGB += sizeGB
	}
	return total, storedGB
}

// Project-based cost query functions (Issue #147 Phase 2)

func runProjectsList(ctx context.Context, region string, jsonOutput bool) error {
	// Load AWS config
	awsCfg, cargoConfig, err := loadAWSConfigForCost(ctx, region)
	if err != nil {
		return err
	}

	// Create cost manager
	costMgr, err := newSpendManager(ctx, cargoConfig, awsCfg, slog.Default())
	if err != nil {
		return fmt.Errorf("failed to create cost manager: %w", err)
	}

	// Get list of projects
	reporter := costMgr.GetReporter()
	projects := reporter.ListProjects()
	// #1391: each project's cost at list prices and net, and the total.
	byProject := make(map[string]pricingpkg.Amount, len(projects))
	var total pricingpkg.Amount
	for _, id := range projects {
		byProject[id] = reporter.GetProjectAmount(id)
		total = total.Plus(byProject[id])
	}

	// Display results
	if jsonOutput {
		output := map[string]interface{}{
			"projects":          projects,
			"count":             len(projects),
			"projects_list_net": byProject,
			"total_list_net":    total,
		}
		encoder := json.NewEncoder(termsafe.Stdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(output)
	}

	// Human-readable output
	if len(projects) == 0 {
		termsafe.Printf("📦 No projects found\n")
		termsafe.Printf("   Projects are created automatically when you upload data to S3.\n")
		termsafe.Printf("   Each upload has a unique project ID (manifest upload ID).\n")
		return nil
	}

	_, _ = fmt.Fprintf(rawStdout(), "📦 %s\n", makeHeader(fmt.Sprintf("%d Projects with Cost Records", len(projects))))
	termsafe.Println()

	v := newListNetView(cargoConfig.CostControl.Pricing.HasContract(), 4, total)
	for i, projectID := range projects {
		termsafe.Printf("   %2d. %s\n", i+1, projectID)
		termsafe.Printf("       Total Cost: %s\n", v.text(byProject[projectID]))
	}
	termsafe.Println()
	termsafe.Printf("   All projects: %s\n", v.text(total))
	termsafe.Println()
	termsafe.Printf("💡 Tip: View details for a project with: cargoship cost project <PROJECT_ID>\n")
	termsafe.Println()

	return nil
}

func runProjectSummary(ctx context.Context, region, projectID, period string, jsonOutput bool) error {
	// Load AWS config
	awsCfg, cargoConfig, err := loadAWSConfigForCost(ctx, region)
	if err != nil {
		return err
	}

	// Create cost manager
	costMgr, err := newSpendManager(ctx, cargoConfig, awsCfg, slog.Default())
	if err != nil {
		return fmt.Errorf("failed to create cost manager: %w", err)
	}

	reporter := costMgr.GetReporter()

	// Get project summary
	summary, err := reporter.GetProjectSummary(projectID)
	if err != nil {
		return fmt.Errorf("failed to get project summary: %w", err)
	}

	// If period specified and not "all", filter by period
	var periodCost float64
	var periodListNet pricingpkg.Amount
	if period != "all" {
		periodCost, err = reporter.GetProjectCostsByPeriod(projectID, period)
		if err != nil {
			return fmt.Errorf("failed to get project costs for period: %w", err)
		}
		if periodListNet, err = reporter.GetProjectAmountByPeriod(projectID, period); err != nil {
			return fmt.Errorf("failed to get project costs for period: %w", err)
		}
	}

	// Display results
	if jsonOutput {
		output := summary
		if period != "all" {
			// Create a modified output with period costs
			outputMap := map[string]interface{}{
				"project_id":                summary.ProjectID,
				"period":                    period,
				"period_cost":               periodCost,
				"period_cost_list_net":      periodListNet,
				"total_cost":                summary.TotalCost,
				"total_savings":             summary.TotalSavings,
				"total_cost_list_net":       summary.TotalCostListNet,
				"total_files":               summary.TotalFiles,
				"total_size_gb":             summary.TotalSizeGB,
				"currency":                  summary.Currency,
				"first_upload":              summary.FirstUpload,
				"last_upload":               summary.LastUpload,
				"by_region":                 summary.ByRegion,
				"by_region_list_net":        summary.ByRegionListNet,
				"by_storage_class":          summary.ByStorageClass,
				"by_storage_class_list_net": summary.ByStorageClassListNet,
				"average_cost_per_gb":       summary.AverageCostPerGB,
				"discounts_applied":         summary.DiscountsApplied,
			}
			encoder := json.NewEncoder(termsafe.Stdout())
			encoder.SetIndent("", "  ")
			return encoder.Encode(outputMap)
		}
		encoder := json.NewEncoder(termsafe.Stdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(output)
	}

	// Human-readable output. #1391: costs are net of the contract pricing,
	// with list and savings beside them when there are any.
	v := newListNetView(cargoConfig.CostControl.Pricing.HasContract(), 4, summary.TotalCostListNet, periodListNet)
	_, _ = fmt.Fprintf(rawStdout(), "📊 %s\n", makeHeader(fmt.Sprintf("Project: %s", projectID)))
	termsafe.Println()

	// Period-specific costs
	if period != "all" {
		_, _ = fmt.Fprintf(rawStdout(), "📅 %s\n", makeHeader(fmt.Sprintf("Period: %s", period)))
		termsafe.Printf("   Period Cost:      $%.4f %s%s\n", periodCost, summary.Currency, v.note(periodListNet))
		termsafe.Println()
	}

	// Overall project stats. TotalCost is already net of the savings: the
	// "Effective Cost" this printed took them off a second time (#1391).
	_, _ = fmt.Fprintf(rawStdout(), "💰 %s\n", makeHeader("Overall Project Costs"))
	termsafe.Printf("   Total Cost:       $%.4f %s%s\n", summary.TotalCost, summary.Currency, v.note(summary.TotalCostListNet))
	termsafe.Printf("   List Cost:        $%.4f %s\n", summary.TotalCostListNet.ListCost, summary.Currency)
	termsafe.Printf("   Total Savings:    $%.4f %s\n", summary.TotalSavings, summary.Currency)
	termsafe.Print(discountsLine("   ", summary.DiscountsApplied))
	termsafe.Println()

	// Data volume
	_, _ = fmt.Fprintf(rawStdout(), "📦 %s\n", makeHeader("Data Volume"))
	termsafe.Printf("   Total Files:      %d\n", summary.TotalFiles)
	termsafe.Printf("   Total Size:       %.2f GB\n", summary.TotalSizeGB)
	termsafe.Printf("   Avg Cost/GB:      $%.6f\n", summary.AverageCostPerGB)
	termsafe.Println()

	// Timeline
	_, _ = fmt.Fprintf(rawStdout(), "📅 %s\n", makeHeader("Timeline"))
	termsafe.Printf("   First Upload:     %s\n", summary.FirstUpload.Format("2006-01-02 15:04:05 MST"))
	termsafe.Printf("   Last Upload:      %s\n", summary.LastUpload.Format("2006-01-02 15:04:05 MST"))
	duration := summary.LastUpload.Sub(summary.FirstUpload)
	if duration > 0 {
		termsafe.Printf("   Duration:         %s\n", duration.Round(time.Second))
	}
	termsafe.Println()

	// Regional breakdown
	if len(summary.ByRegion) > 0 {
		_, _ = fmt.Fprintf(rawStdout(), "🌍 %s\n", makeHeader("Cost by Region"))
		for region, regionCost := range summary.ByRegion {
			percent := percentOf(regionCost, summary.TotalCost)
			termsafe.Printf("   %-20s $%.4f (%.1f%%)%s\n", region, regionCost, percent, v.note(summary.ByRegionListNet[region]))
		}
		termsafe.Println()
	}

	// Storage class breakdown
	if len(summary.ByStorageClass) > 0 {
		_, _ = fmt.Fprintf(rawStdout(), "💾 %s\n", makeHeader("Cost by Storage Class"))
		for class, classCost := range summary.ByStorageClass {
			percent := percentOf(classCost, summary.TotalCost)
			termsafe.Printf("   %-25s $%.4f (%.1f%%)%s\n", class, classCost, percent, v.note(summary.ByStorageClassListNet[class]))
		}
		termsafe.Println()
	}

	return nil
}

// percentOf is part as a percentage of whole, or 0 when whole isn't above 0
// (#1608): a project whose records cost nothing printed "NaN%".
func percentOf(part, whole float64) float64 {
	if whole <= 0 {
		return 0
	}
	return part / whole * 100
}

// runForecast generates cost forecasts using the forecast engine
func runForecast(ctx context.Context, region, projectID, modelStr string, days int, jsonOutput bool) error {
	// #1348: the flags are checked before the store is read, and a bad one is
	// a usage error.
	var model cost.ForecastModel
	switch strings.ToLower(modelStr) {
	case "linear":
		model = cost.ForecastModelLinear
	case "exponential":
		model = cost.ForecastModelExponential
	case "moving_average":
		model = cost.ForecastModelMovingAverage
	case "ensemble":
		model = cost.ForecastModelEnsemble
	default:
		return fmt.Errorf("%w: invalid forecast --model %s (choose: linear, exponential, moving_average, ensemble)", ErrUsage, modelStr)
	}
	if days < 7 || days > 90 {
		return fmt.Errorf("%w: --days must be between 7 and 90 (got %d)", ErrUsage, days)
	}

	// Load cost manager
	costMgr, err := loadCostManagerWithRegion(ctx, region)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}

	// Create forecast engine
	engine := cost.NewForecastEngine(costMgr.GetReporter())

	// Generate forecast
	forecast, err := engine.GenerateForecast(projectID, model, days)
	if err != nil {
		return fmt.Errorf("failed to generate forecast: %w", err)
	}

	// JSON output
	if jsonOutput {
		encoder := json.NewEncoder(termsafe.Stdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(forecast)
	}

	// Human-readable output
	scope := "all projects (global)"
	if projectID != "" {
		scope = fmt.Sprintf("project %s", projectID)
	}

	_, _ = fmt.Fprintf(rawStdout(), "📈 %s\n", makeHeader(fmt.Sprintf("Cost Forecast for %s", scope)))
	termsafe.Println()

	termsafe.Printf("Model:              %s\n", forecast.Model)
	termsafe.Printf("Generated:          %s\n", forecast.GeneratedAt.Format(time.RFC3339))
	termsafe.Printf("Historical Data:    %d days\n", forecast.HistoricalDays)
	termsafe.Printf("Forecast Period:    %d days\n", forecast.ForecastDays)
	termsafe.Printf("Base Cost:          $%.2f\n", forecast.BaseCost)
	termsafe.Printf("Base Date:          %s\n", forecast.BaseDate.Format("2006-01-02"))
	termsafe.Println()

	_, _ = fmt.Fprintf(rawStdout(), "📊 %s\n", makeHeader("Cost Predictions"))
	if forecast.Predicted7Days > 0 {
		termsafe.Printf("   7 days:          $%.2f\n", forecast.Predicted7Days)
	}
	if forecast.Predicted14Days > 0 {
		termsafe.Printf("   14 days:         $%.2f\n", forecast.Predicted14Days)
	}
	if forecast.Predicted30Days > 0 {
		termsafe.Printf("   30 days:         $%.2f\n", forecast.Predicted30Days)
	}
	if forecast.Predicted60Days > 0 {
		termsafe.Printf("   60 days:         $%.2f\n", forecast.Predicted60Days)
	}
	if forecast.Predicted90Days > 0 {
		termsafe.Printf("   90 days:         $%.2f\n", forecast.Predicted90Days)
	}
	termsafe.Println()

	// Confidence intervals
	if forecast.Confidence30Days != nil {
		_, _ = fmt.Fprintf(rawStdout(), "🎯 %s\n", makeHeader("30-Day Confidence Interval (95%)"))
		termsafe.Printf("   Prediction:      $%.2f\n", forecast.Confidence30Days.Prediction)
		termsafe.Printf("   Lower Bound:     $%.2f\n", forecast.Confidence30Days.LowerBound)
		termsafe.Printf("   Upper Bound:     $%.2f\n", forecast.Confidence30Days.UpperBound)
		termsafe.Println()
	}

	// Model accuracy
	_, _ = fmt.Fprintf(rawStdout(), "✅ %s\n", makeHeader("Model Accuracy"))
	termsafe.Printf("   R² Score:        %.3f (%.1f%%)\n", forecast.R2Score, forecast.R2Score*100)
	termsafe.Printf("   MAE:             $%.2f\n", forecast.MeanAbsoluteError)
	termsafe.Printf("   RMSE:            $%.2f\n", forecast.RootMeanSquaredError)
	termsafe.Printf("   Accuracy:        %.1f%%\n", forecast.ModelAccuracy*100)
	termsafe.Println()

	return nil
}

// runBurnrate analyzes burn rates with trend detection
func runBurnrate(ctx context.Context, region, projectID string, days int, jsonOutput bool) error {
	// #1348: checked before the store is read; a bad value is a usage error.
	if days < 7 || days > 365 {
		return fmt.Errorf("%w: --days must be between 7 and 365 (got %d)", ErrUsage, days)
	}

	// Load cost manager
	costMgr, err := loadCostManagerWithRegion(ctx, region)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}

	// Create forecast engine
	engine := cost.NewForecastEngine(costMgr.GetReporter())

	// Analyze burn rate
	analysis, err := engine.AnalyzeBurnRate(projectID, days)
	if err != nil {
		return fmt.Errorf("failed to analyze burn rate: %w", err)
	}

	// JSON output
	if jsonOutput {
		encoder := json.NewEncoder(termsafe.Stdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(analysis)
	}

	// Human-readable output
	scope := "all projects (global)"
	if projectID != "" {
		scope = fmt.Sprintf("project %s", projectID)
	}

	_, _ = fmt.Fprintf(rawStdout(), "🔥 %s\n", makeHeader(fmt.Sprintf("Burn Rate Analysis for %s", scope)))
	termsafe.Println()

	_, _ = fmt.Fprintf(rawStdout(), "📊 %s\n", makeHeader("Current Burn Rates"))
	termsafe.Printf("   Daily:           $%.2f/day\n", analysis.CurrentDailyRate)
	if analysis.CurrentWeeklyRate > 0 {
		termsafe.Printf("   Weekly:          $%.2f/week\n", analysis.CurrentWeeklyRate)
	}
	if analysis.CurrentMonthlyRate > 0 {
		termsafe.Printf("   Monthly:         $%.2f/month\n", analysis.CurrentMonthlyRate)
	}
	termsafe.Println()

	_, _ = fmt.Fprintf(rawStdout(), "📈 %s\n", makeHeader("Historical Statistics"))
	termsafe.Printf("   Average:         $%.2f/day\n", analysis.AverageDailyRate)
	termsafe.Printf("   Min:             $%.2f/day\n", analysis.MinDailyRate)
	termsafe.Printf("   Max:             $%.2f/day\n", analysis.MaxDailyRate)
	termsafe.Printf("   Std Dev:         $%.2f\n", analysis.StdDevDailyRate)
	termsafe.Printf("   Volatility:      %.1f%%\n", analysis.Volatility*100)
	termsafe.Println()

	_, _ = fmt.Fprintf(rawStdout(), "📉 %s\n", makeHeader("Trend Analysis"))
	var trendIcon string
	switch analysis.TrendDirection {
	case "increasing":
		trendIcon = "📈"
	case "decreasing":
		trendIcon = "📉"
	default:
		trendIcon = "➡️"
	}
	termsafe.Printf("   Direction:       %s %s\n", trendIcon, analysis.TrendDirection)
	termsafe.Printf("   Strength:        %.1f%%\n", analysis.TrendStrength*100)
	termsafe.Printf("   Acceleration:    $%.2f/day²\n", analysis.AccelerationRate)
	termsafe.Println()

	_, _ = fmt.Fprintf(rawStdout(), "🔮 %s\n", makeHeader("Predicted Burn Rates"))
	termsafe.Printf("   30 days:         $%.2f/day\n", analysis.PredictedDailyRate30Days)
	termsafe.Printf("   60 days:         $%.2f/day\n", analysis.PredictedDailyRate60Days)
	termsafe.Printf("   90 days:         $%.2f/day\n", analysis.PredictedDailyRate90Days)
	termsafe.Println()

	// Confidence intervals
	if ci95, ok := analysis.ConfidenceIntervals[95]; ok {
		_, _ = fmt.Fprintf(rawStdout(), "🎯 %s\n", makeHeader("Confidence Interval (95%)"))
		termsafe.Printf("   Prediction:      $%.2f/day\n", ci95.Prediction)
		termsafe.Printf("   Lower Bound:     $%.2f/day\n", ci95.LowerBound)
		termsafe.Printf("   Upper Bound:     $%.2f/day\n", ci95.UpperBound)
		termsafe.Println()
	}

	return nil
}

// runExhaustion predicts when budget will be exhausted, from spent, or the
// cost records' total when spentGiven is false (#2958: a spent of 0 was taken
// for none).
func runExhaustion(ctx context.Context, region, projectID string, budget, spent float64, spentGiven, jsonOutput bool) error {
	// Load cost manager
	costMgr, err := loadCostManagerWithRegion(ctx, region)
	if err != nil {
		return fmt.Errorf("failed to load cost manager: %w", err)
	}

	// Create forecast engine
	engine := cost.NewForecastEngine(costMgr.GetReporter())

	// If spent not provided, calculate from cost records
	if !spentGiven {
		if projectID != "" {
			spent = costMgr.GetReporter().GetProjectCosts(projectID)
		} else {
			// Get global costs (current month as default)
			spent = costMgr.GetReporter().GetCurrentMonthCosts()
		}
	}

	// Validate budget
	if budget <= 0 {
		return fmt.Errorf("budget must be > 0 (got %.2f)", budget)
	}

	// Predict exhaustion
	forecast, err := engine.PredictBudgetExhaustion(projectID, budget, spent)
	if err != nil {
		return fmt.Errorf("failed to predict budget exhaustion: %w", err)
	}

	// JSON output
	if jsonOutput {
		encoder := json.NewEncoder(termsafe.Stdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(forecast)
	}

	// Human-readable output
	scope := "all projects (global)"
	if projectID != "" {
		scope = fmt.Sprintf("project %s", projectID)
	}

	_, _ = fmt.Fprintf(rawStdout(), "⚠️  %s\n", makeHeader(fmt.Sprintf("Budget Exhaustion Prediction for %s", scope)))
	termsafe.Println()

	_, _ = fmt.Fprintf(rawStdout(), "💰 %s\n", makeHeader("Budget Status"))
	termsafe.Printf("   Total Budget:    $%.2f\n", budget)
	termsafe.Printf("   Current Spend:   $%.2f\n", spent)
	termsafe.Printf("   Remaining:       $%.2f\n", budget-spent)
	termsafe.Printf("   Usage:           %.1f%%\n", (spent/budget)*100)
	termsafe.Println()

	// Exhaustion prediction
	_, _ = fmt.Fprintf(rawStdout(), "📅 %s\n", makeHeader("Exhaustion Forecast"))
	if forecast.BudgetExhaustionDate != nil {
		if forecast.DaysUntilExhaustion == 0 {
			termsafe.Printf("   Status:          ⚠️  BUDGET EXHAUSTED\n")
			termsafe.Printf("   Exhausted On:    %s (today)\n", forecast.BudgetExhaustionDate.Format("2006-01-02"))
			termsafe.Printf("   Probability:     %.0f%%\n", forecast.ExhaustionProbability*100)
		} else if forecast.DaysUntilExhaustion > 0 {
			termsafe.Printf("   Exhaustion Date: %s\n", forecast.BudgetExhaustionDate.Format("2006-01-02"))
			termsafe.Printf("   Days Until:      %d days\n", forecast.DaysUntilExhaustion)
			termsafe.Printf("   Probability:     %.1f%% (of running out by then)\n", forecast.ExhaustionProbability*100)

			// Warning levels
			if forecast.DaysUntilExhaustion <= 7 {
				termsafe.Printf("   Warning:         🔴 CRITICAL - Budget exhausts within a week\n")
			} else if forecast.DaysUntilExhaustion <= 14 {
				termsafe.Printf("   Warning:         🟡 HIGH - Budget exhausts within 2 weeks\n")
			} else if forecast.DaysUntilExhaustion <= 30 {
				termsafe.Printf("   Warning:         🟠 MEDIUM - Budget exhausts within a month\n")
			} else {
				termsafe.Printf("   Warning:         🟢 LOW - Budget exhausts in %d days\n", forecast.DaysUntilExhaustion)
			}
		}
	} else {
		// #1367: the forecast stays within the budget; the probability is the
		// chance it runs out within the 90 days anyway.
		termsafe.Printf("   Status:          ✅ Forecast stays within the budget for 90 days\n")
		termsafe.Printf("   Probability:     %.1f%% (of running out within 90 days)\n", forecast.ExhaustionProbability*100)
	}
	termsafe.Println()

	// Forecast details
	_, _ = fmt.Fprintf(rawStdout(), "📈 %s\n", makeHeader("Cost Forecast"))
	termsafe.Printf("   Model:           %s\n", forecast.Model)
	termsafe.Printf("   Base Cost:       $%.2f\n", forecast.BaseCost)
	if forecast.Predicted30Days > 0 {
		termsafe.Printf("   30-day Forecast: $%.2f\n", forecast.Predicted30Days)
	}
	if forecast.Predicted90Days > 0 {
		termsafe.Printf("   90-day Forecast: $%.2f\n", forecast.Predicted90Days)
	}
	termsafe.Println()

	return nil
}

// loadCostManagerWithRegion loads cost manager with specific region
func loadCostManagerWithRegion(ctx context.Context, region string) (*cost.Manager, error) {
	// Load AWS config with region (#986: "" = AWS_REGION / the profile)
	awsCfg, err := loadAWSConfig(ctx, region, "")
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	// The defaults and the config file's cost_control pricing (#1391).
	cargoConfig := costConfig()

	// Create cost manager
	costMgr, err := newSpendManager(ctx, cargoConfig, awsCfg, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create cost manager: %w", err)
	}

	return costMgr, nil
}

// newSpendManager builds the cost manager that the cost commands, dashboard
// and fleet monitor read recorded spend and budgets from: the store the budget
// gates enforce from (gateBudgetStore: CARGOSHIP_BUDGET_STORE, else the config
// file's cost_control.budget_store_location, else the default file). They used
// cost.NewManager, which reads only the local default store, so with an s3://
// store or the config key they reported from a different store than the one
// budgets are enforced from (#1347). Commands that only price (cost estimate,
// cost pricing) keep cost.NewManager: they need no store.
func newSpendManager(ctx context.Context, cargoConfig *cargoconfig.AWSConfig, awsCfg aws.Config, logger *slog.Logger) (*cost.Manager, error) {
	gate, err := gateBudgetStore()
	if err != nil {
		return nil, err
	}
	return cost.NewManagerWithStoreSpec(ctx, &cargoConfig.CostControl, awsCfg, logger, gate.spec)
}

// runBenchmarkCompare calculates cost comparison for benchmark scenarios (Issue #165)
func runBenchmarkCompare(
	ctx context.Context,
	region, tool string,
	sizeGB float64,
	fileCount int64,
	compressionRatio, dedupRatio float64,
	storageClass cargoconfig.StorageClass,
	showChart bool,
) error {
	// Load AWS config
	awsCfg, cargoConfig, err := loadAWSConfigForCost(ctx, region)
	if err != nil {
		return err
	}

	// Create pricing manager
	pricingMgr, err := cost.NewPricingManager(&cargoConfig.CostControl.Pricing, awsCfg, slog.Default())
	if err != nil {
		return fmt.Errorf("failed to create pricing manager: %w", err)
	}

	// Create benchmark calculator
	benchmarkCalc := cost.NewBenchmarkCostCalculator(pricingMgr, region)

	var result interface{}
	var cargoshipCost *cost.BenchmarkCostComparison
	var competitorCost *cost.BenchmarkCostComparison

	if tool == "" || tool == "cargoship" {
		// Calculate CargoShip cost with optimizations
		cargoshipCost, err = benchmarkCalc.CalculateCargoShipCost(
			ctx,
			"benchmark",
			sizeGB,
			fileCount,
			compressionRatio,
			dedupRatio,
			storageClass,
		)
		if err != nil {
			return fmt.Errorf("failed to calculate CargoShip cost: %w", err)
		}

		if tool == "cargoship" {
			result = cargoshipCost
		} else {
			// Calculate competitor cost for comparison
			competitorCost, err = benchmarkCalc.CalculateCompetitorCost(
				ctx,
				"benchmark",
				"competitor",
				sizeGB,
				fileCount,
			)
			if err != nil {
				return fmt.Errorf("failed to calculate competitor cost: %w", err)
			}

			// Compare costs
			comparison := benchmarkCalc.CompareCosts(cargoshipCost, competitorCost)
			result = comparison
		}
	} else {
		// Calculate competitor cost only
		competitorCost, err = benchmarkCalc.CalculateCompetitorCost(
			ctx,
			"benchmark",
			tool,
			sizeGB,
			fileCount,
		)
		if err != nil {
			return fmt.Errorf("failed to calculate cost: %w", err)
		}
		result = competitorCost
	}

	// Display ASCII charts if requested
	if showChart {
		termsafe.Println()
		termsafe.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
		termsafe.Println("                         COST BENCHMARK COMPARISON")
		termsafe.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
		termsafe.Println()

		// Show comparison table if we have both costs
		if cargoshipCost != nil && competitorCost != nil {
			termsafe.Print(cost.ComparisonTable(cargoshipCost, competitorCost))
			termsafe.Println()
			_, _ = fmt.Fprint(rawStdout(), cost.CostComparisonChart(cargoshipCost.AnnualTCO, competitorCost.AnnualTCO, "CargoShip", "Competitor"))
			termsafe.Println()
		}

		// Show CargoShip advantages if available
		if cargoshipCost != nil && cargoshipCost.CargoShipAdvantages != nil {
			_, _ = fmt.Fprint(rawStdout(), cost.SavingsBreakdownChart(cargoshipCost.CargoShipAdvantages))
			termsafe.Println()
		}

		// Show monthly vs annual projection
		if cargoshipCost != nil {
			_, _ = fmt.Fprint(rawStdout(), cost.MonthlyVsAnnualChart(
				cargoshipCost.MonthlyRunningCost,
				cargoshipCost.TotalUploadCost,
				cargoshipCost.AnnualTCO,
			))
		} else if competitorCost != nil {
			_, _ = fmt.Fprint(rawStdout(), cost.MonthlyVsAnnualChart(
				competitorCost.MonthlyRunningCost,
				competitorCost.TotalUploadCost,
				competitorCost.AnnualTCO,
			))
		}

		termsafe.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
		termsafe.Println()

		return nil
	}

	// Output as JSON (default behavior for script integration)
	encoder := json.NewEncoder(termsafe.Stdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}

// runCostSummary implements `cargoship cost summary` (Issue #186).
func runCostSummary(ctx context.Context, region, dvcStage, gitCommit string, jsonOutput bool) error {
	awsCfg, cargoConfig, err := loadAWSConfigForCost(ctx, region)
	if err != nil {
		return err
	}

	costMgr, err := newSpendManager(ctx, cargoConfig, awsCfg, slog.Default())
	if err != nil {
		return fmt.Errorf("failed to create cost manager: %w", err)
	}

	if dvcStage != "" {
		summary, err := costMgr.QueryCostsByDVCStage(dvcStage)
		if err != nil {
			return err
		}

		if jsonOutput {
			enc := json.NewEncoder(termsafe.Stdout())
			enc.SetIndent("", "  ")
			return enc.Encode(summary)
		}

		termsafe.Printf("DVC Stage: %s\n", summary.DVCStage)
		termsafe.Printf("  Total cost:    $%.4f %s\n", summary.TotalCost, summary.Currency)
		termsafe.Printf("  Total size:    %.3f GB\n", summary.TotalSizeGB)
		termsafe.Printf("  Records:       %d\n", summary.RecordCount)
		termsafe.Printf("  First run:     %s\n", summary.FirstRun.Format(time.RFC3339))
		termsafe.Printf("  Last run:      %s\n", summary.LastRun.Format(time.RFC3339))
		if len(summary.ByCommit) > 0 {
			termsafe.Println("  By commit:")
			for commit, c := range summary.ByCommit {
				termsafe.Printf("    %s  $%.4f\n", commit, c)
			}
		}
		return nil
	}

	// gitCommit path
	records, err := costMgr.QueryCostsByGitCommit(gitCommit)
	if err != nil {
		return err
	}

	if jsonOutput {
		enc := json.NewEncoder(termsafe.Stdout())
		enc.SetIndent("", "  ")
		return enc.Encode(records)
	}

	totalCost := 0.0
	for _, r := range records {
		totalCost += r.Cost
	}
	termsafe.Printf("Git commit: %s\n", gitCommit)
	termsafe.Printf("  Records:    %d\n", len(records))
	termsafe.Printf("  Total cost: $%.4f\n", totalCost)
	termsafe.Println("  Records:")
	for _, r := range records {
		dvcInfo := ""
		if r.DVCStage != "" {
			dvcInfo = fmt.Sprintf(" [stage: %s]", r.DVCStage)
		}
		termsafe.Printf("    %s  %s  $%.4f%s\n",
			r.Timestamp.Format("2006-01-02T15:04:05Z"),
			r.FileName,
			r.Cost,
			dvcInfo,
		)
	}
	return nil
}

// runComplianceReport implements `cargoship cost report --format compliance` (Issue #187).
func runComplianceReport(ctx context.Context, region, budgetID, grantNumber, agency, outputFile string, jsonOutput bool) error {
	if budgetID == "" { // #1309: the command line's mistakes exit 2
		return fmt.Errorf("%w: --budget is required for compliance reports", ErrUsage)
	}
	if grantNumber == "" {
		return fmt.Errorf("%w: --grant is required for compliance reports", ErrUsage)
	}

	awsCfg, cargoConfig, err := loadAWSConfigForCost(ctx, region)
	if err != nil {
		return err
	}

	costMgr, err := newSpendManager(ctx, cargoConfig, awsCfg, slog.Default())
	if err != nil {
		return fmt.Errorf("failed to create cost manager: %w", err)
	}

	var report *cost.ComplianceReport
	switch strings.ToUpper(agency) {
	case "NIH":
		report, err = costMgr.GenerateNIHComplianceReport(budgetID, grantNumber)
	case "NSF":
		report, err = costMgr.GenerateNSFComplianceReport(budgetID, grantNumber)
	default: // #1331: never a silent NSF report for another agency
		return fmt.Errorf("%w: --agency must be NSF or NIH, got %q", ErrUsage, agency)
	}
	if err != nil {
		return err
	}

	var output string
	if jsonOutput {
		enc := json.NewEncoder(termsafe.Stdout())
		enc.SetIndent("", "  ")
		if outputFile != "" {
			f, ferr := os.Create(outputFile)
			if ferr != nil {
				return fmt.Errorf("failed to create output file: %w", ferr)
			}
			defer func() { _ = f.Close() }()
			enc = json.NewEncoder(f)
			enc.SetIndent("", "  ")
		}
		return enc.Encode(report)
	}

	output = cost.FormatComplianceReportText(report)
	if outputFile != "" {
		if werr := os.WriteFile(outputFile, []byte(output), 0o644); werr != nil {
			return fmt.Errorf("failed to write output file: %w", werr)
		}
		_, _ = fmt.Fprintf(termsafe.Stderr(), "Compliance report written to %s\n", outputFile)
		return nil
	}
	termsafe.Print(output)
	return nil
}

// runCostHistory renders the opt-in per-upload outcome history (#261). When the
// history is disabled it prints how to enable it rather than erroring, so the
// command is discoverable.
func runCostHistory(cmd *cobra.Command, limit int, jsonOutput bool) error {
	store, err := uploadHistoryStore() // #1464: the config file's location too
	if err != nil {
		return err
	}
	if !store.Enabled() {
		if jsonOutput {
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode([]cost.UploadOutcome{})
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Per-upload outcome history is disabled (opt-in).")
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Enable it with CARGOSHIP_UPLOAD_HISTORY=1 (or a file path),")
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "or set cost_control.upload_history_location in your config.")
		return nil
	}

	records, err := store.LoadOutcomes()
	if err != nil {
		return fmt.Errorf("load upload history: %w", err)
	}

	// Show most recent first; apply the limit after reversing.
	reversed := make([]*cost.UploadOutcome, len(records))
	for i, r := range records {
		reversed[len(records)-1-i] = r
	}
	if limit > 0 && len(reversed) > limit {
		reversed = reversed[:limit]
	}

	if jsonOutput {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(reversed)
	}

	if len(reversed) == 0 {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No upload outcomes recorded yet.")
		return nil
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "📦 Upload Outcome History (%d record(s), showing %d)\n\n", len(records), len(reversed))
	for _, r := range reversed {
		status := "✅"
		if !r.Success {
			status = "❌"
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s %s  %s\n", status, r.Timestamp.Format("2006-01-02 15:04"), r.UploadID)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "   %d files, %.2f GB, %d chunks, %d shards, %s L%d\n",
			r.FileCount, float64(r.TotalBytes)/(1024*1024*1024), r.ChunkCount, r.ShardCount,
			r.CompressionType, r.CompressionLevel)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "   ratio=%.3f, %.1f MB/s, %v, cost=$%.4f\n\n",
			r.CompressionRatio, r.ThroughputMBps, r.Duration.Round(time.Second), r.Cost)
	}
	return nil
}
