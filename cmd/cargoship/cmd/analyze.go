package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/charmbracelet/lipgloss"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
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

AWS costs are priced as estimate prices them: live from the AWS Price List API
(pricing:GetProducts, with --profile's credentials), else from the built-in
price table, named on stderr once per storage class and component with the
reason and the table's date. They are net of the config file's contract pricing
(cost_control.pricing: discounts, price_overrides), with the list price and the
savings beside when it is set; --format json gives each figure's list_cost,
net_cost and savings in its _list_net object, and each price's source in
price_sources. Another provider is priced from CargoShip's built-in flat rates
for it, which contract pricing never changes.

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
	cmd.Flags().StringVar(&analyzeProfile, "profile", "", "AWS profile to use"+awsProfileNote)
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
		return fmt.Errorf("%w: invalid S3 URL: %w", ErrUsage, err) // #1463
	}

	// Issue #170 Phase 3: Validate storage provider
	provider, err := costs.ValidateProvider(analyzeProvider)
	if err != nil {
		return fmt.Errorf("%w: --provider: %w", ErrUsage, err)
	}
	// #1463: checked only after the whole bucket had been scanned.
	if analyzeFormat != "table" && analyzeFormat != "json" {
		return fmt.Errorf("%w: unsupported --format %q (want table or json)", ErrUsage, analyzeFormat)
	}
	// #1651: it is the list's MaxKeys, so 0 or less failed the scan, and
	// without --sampling nothing reads it.
	if !analyzeEnableSampling {
		if err := flagsApplyOnly(cmd, "with --sampling", "sample-size"); err != nil {
			return err
		}
	} else if analyzeSampleSize < 1 || analyzeSampleSize > math.MaxInt32 {
		return fmt.Errorf("%w: --sample-size must be 1 or more (at most %d), got %d", ErrUsage, math.MaxInt32, analyzeSampleSize)
	}

	// #894: with --format json, stdout is the JSON report alone.
	progress := termsafe.Stdout()
	if analyzeFormat == "json" {
		progress = termsafe.Stderr()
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
			_, _ = fmt.Fprintf(termsafe.Raw(progress), "\rScanning... Objects: %s | Size: %s", // #2815: \r redraws the line
				humanize.Comma(stats.ObjectCount),
				humanize.Bytes(uint64(stats.TotalSize)))
		})
	}

	// Issue #170 Phase 3: Create S3 analyzer with provider information
	analyzer := costs.NewS3AnalyzerWithProvider(analyzeCalculator(ctx, cmd, provider, region), scanner, region, provider)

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
		return outputAnalysisJSON(termsafe.Stdout(), result)
	case "table":
		return outputAnalysisTable(termsafe.Stdout(), result, showSavings, contractConfigured())
	default:
		return fmt.Errorf("unsupported format: %s", analyzeFormat)
	}
}

// analyzeCalculator is the calculator analyze prices with (#1397). For AWS it
// is estimate's: live from the AWS Price List API, as --profile's credentials
// allow, else from the built-in table, saying so on stderr once per class,
// component and reason; and net of the config file's contract pricing. Another provider is
// priced from its own flat rates, so it reads no AWS price at all.
func analyzeCalculator(ctx context.Context, cmd *cobra.Command, provider costs.StorageProvider, region string) *costs.Calculator {
	if provider != costs.ProviderAWS {
		return costs.NewCalculator(region)
	}
	return createCalculatorWithRealTimePricing(ctx, analyzeProfile, region).
		WarnFallbacks(pricingfallback.NewNotifier(cmd.ErrOrStderr(), time.Now).Warn).
		WithContract(userContract())
}

// outputAnalysisJSON outputs analysis results in JSON format
func outputAnalysisJSON(w io.Writer, result *costs.S3AnalysisResult) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}

// sameAmount is whether a and b are the same cost, at list and net, but for
// the rounding of summing it in another order.
func sameAmount(a, b pricingpkg.Amount) bool {
	near := func(x, y float64) bool { return math.Abs(x-y) <= 1e-9*math.Max(1, math.Abs(y)) }
	return near(a.ListCost, b.ListCost) && near(a.NetCost, b.NetCost)
}

// analysisPrices says where an analysis's prices came from (#1397): the AWS
// sources, or the provider's flat rates.
func analysisPrices(result *costs.S3AnalysisResult) string {
	switch {
	case result.ProviderRates != "":
		return result.ProviderRates
	case len(result.PriceSources) == 0:
		return "none needed: the bucket holds no objects"
	default:
		return priceSourceSummary(result.PriceSources)
	}
}

// outputAnalysisTable outputs analysis results in table format. contract is
// whether the config file sets contract pricing: the costs then show their list
// price and savings beside the net (#1397), as they do when any has savings.
func outputAnalysisTable(w io.Writer, result *costs.S3AnalysisResult, showSavings, contract bool) error {
	// #1397: AWS costs are net of the contract pricing, with the list price and
	// the savings beside when it is set or saves anything. Another provider's
	// never are: list and net are the same, so they aren't shown.
	cur := result.CurrentCosts
	amounts := []pricingpkg.Amount{cur.StorageCostListNet, cur.MonitoringFeesListNet, cur.RequestCostsListNet, cur.TotalMonthlyCostListNet}
	if result.MigrationCost != nil {
		amounts = append(amounts, result.MigrationCost.TotalCostListNet)
	}
	v := listNetView{digits: 2}
	if result.ProviderRates == "" {
		v = newListNetView(contract, 2, amounts...)
	}
	// cost is a figure's net cost and, when shown, its list price and savings.
	cost := func(a pricingpkg.Amount, net float64) string { return v.text(listNetOr(a, net)) }
	// #2502's round-2 review: a bound's figures round the way it errs, the
	// current costs down when they are the least they can be and the
	// projection up when it is the most (#2469), as the dashboard's do. To
	// the nearest, the projection was under the most it bounds, and today's
	// less the projection wasn't the savings shown. #2502's round-3 review:
	// the contract savings beside it are a bound the same way, so the net
	// and the savings are each rounded so, and the list is their sum. As
	// the rounded list less the rounded net, the savings added up but were
	// on the wrong side of their bound about half the time.
	bound := func(bound bool, to func(x, scale float64) float64) func(pricingpkg.Amount, float64) pricingpkg.Amount {
		return func(a pricingpkg.Amount, net float64) pricingpkg.Amount {
			a = listNetOr(a, net)
			if !bound {
				return a
			}
			net, saved := to(a.NetCost, 100), to(a.ListCost-a.NetCost, 100)
			return pricingpkg.Amount{ListCost: net + saved, NetCost: net, Savings: saved}
		}
	}
	atLeastCur := bound(cur.PerObjectAtLeast, costs.RoundDown)
	atMostProj := bound(result.ProjectedCosts != nil && result.ProjectedCosts.PerObjectAtMost, costs.RoundUp)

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

	// bounded says a side is a bound (#2469): the current costs at least,
	// the projection at most, so the savings are the least they can be.
	bounded := cur.PerObjectAtLeast || result.ProjectedCosts != nil && result.ProjectedCosts.PerObjectAtMost
	// least and most round a lower bound down and an upper one up, to a
	// multiple of 1/scale, when the figures are bounds (#2502's review): to
	// the nearest, a bound could be over the least or under the most it
	// bounds. They aren't rounded otherwise.
	least, most := func(x, _ float64) float64 { return x }, func(x, _ float64) float64 { return x }
	if bounded {
		least, most = costs.RoundDown, costs.RoundUp
	}
	// changeNote is how a projected cost compares with the current one
	// (costs.CostChange), after sep, styled as a saving or, for an
	// increase, a warning; or "" (#2488). increase says it is one.
	changeNote := func(sep string, current, projected float64) (note string, increase bool) {
		note, increase = costs.CostChange(current, projected, bounded)
		switch {
		case note == "":
			return "", false
		case increase:
			return sep + warningStyle.Render(note), true
		}
		return sep + savingsStyle.Render(note), false
	}

	// #2815: the styles' colors are the CLI's own, so the table is written
	// to w's termsafe.Raw, and each value a listing or the operator names is
	// made terminal-safe (styled, termsafe.String).
	raw := termsafe.Raw(w)
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(raw, format, a...) }
	ln := func(a ...any) { _, _ = fmt.Fprintln(raw, a...) }

	// Header
	ln()
	ln(titleStyle.Render("═══════════════════════════════════════════════════════════"))
	ln(titleStyle.Render("📊 S3 COST ANALYSIS"))
	ln(titleStyle.Render("═══════════════════════════════════════════════════════════"))
	ln()

	// Bucket information
	p("%s: %s\n", headerStyle.Render("Bucket"), styled(valueStyle, "s3://"+result.BucketName))
	if result.Prefix != "" {
		p("%s: %s\n", headerStyle.Render("Prefix"), styled(valueStyle, result.Prefix))
	}
	p("%s: %s\n", headerStyle.Render("Region"), styled(valueStyle, result.Region))
	if result.IsSampled {
		p("%s: %s (based on %s sample)\n",
			warningStyle.Render("Note"),
			warningStyle.Render("Estimated values"),
			humanize.Comma(int64(result.BucketStats.SampleSize)))
	}
	ln()

	// Bucket statistics
	ln(headerStyle.Render("📦 Bucket Statistics:"))
	p("   Total Objects:        %s\n", humanize.Comma(result.BucketStats.ObjectCount))
	p("   Total Size:           %s\n", humanize.Bytes(uint64(result.BucketStats.TotalSize)))
	p("   Average Object Size:  %s\n", humanize.Bytes(uint64(result.BucketStats.AverageSize)))
	ln()

	// File size distribution
	ln(headerStyle.Render("📏 Size Distribution:"))
	p("   Small (<1 MB):        %s\n", humanize.Comma(result.BucketStats.SmallFiles))
	p("   Medium (1-100 MB):    %s\n", humanize.Comma(result.BucketStats.MediumFiles))
	p("   Large (100MB-1GB):    %s\n", humanize.Comma(result.BucketStats.LargeFiles))
	p("   Huge (>1 GB):         %s\n", humanize.Comma(result.BucketStats.HugeFiles))
	ln()

	// Storage class distribution
	if len(result.BucketStats.StorageClassCounts) > 0 {
		ln(headerStyle.Render("💾 Storage Class Distribution:"))
		classes := make([]string, 0, len(result.BucketStats.StorageClassCounts))
		for class := range result.BucketStats.StorageClassCounts {
			classes = append(classes, string(class))
		}
		slices.Sort(classes)
		for _, class := range classes {
			count := result.BucketStats.StorageClassCounts[s3types.ObjectStorageClass(class)]
			sizeBytes := result.BucketStats.StorageClassSizes[s3types.ObjectStorageClass(class)]
			p("   %-25s %12s  (%s)\n",
				termsafe.String(class),
				humanize.Comma(count),
				humanize.Bytes(uint64(sizeBytes)))
		}
		ln()
	}

	// Current costs
	ln(titleStyle.Render("💰 CURRENT MONTHLY COSTS"))
	ln(titleStyle.Render("═══════════════════════════════════════════════════════════"))
	ln()

	p("   Storage Cost:         %s\n", v.text(atLeastCur(cur.StorageCostListNet, cur.StorageCost)))
	if cur.MonitoringFees > 0 {
		p("   Monitoring Fees:      %s  %s\n",
			v.text(atLeastCur(cur.MonitoringFeesListNet, cur.MonitoringFees)),
			warningStyle.Render("(INTELLIGENT_TIERING)"))
	}
	p("   Request Costs:        %s  (estimated)\n", cost(cur.RequestCostsListNet, cur.RequestCosts))
	ln()
	total := atLeastCur(cur.TotalMonthlyCostListNet, cur.TotalMonthlyCost)
	p("   %s:  %s%s\n",
		headerStyle.Render("Total Monthly Cost"),
		valueStyle.Render(fmt.Sprintf("$%.2f", total.NetCost)), v.note(total))
	annualCost := atLeastCur(cur.TotalAnnualCostListNet, cur.TotalAnnualCost)
	p("   %s: %s%s\n",
		headerStyle.Render("Annual Cost"),
		valueStyle.Render(fmt.Sprintf("$%.2f", annualCost.NetCost)), v.note(annualCost))
	if cur.PerObjectAtLeast { // #2469
		ln("   At least: the objects' sizes weren't counted, so each is billed the least S3 can bill it (the 128 KB minimum, the monitoring fee).")
	}
	if v.always {
		_, _ = fmt.Fprint(w, discountsLine("   ", result.DiscountsApplied))
		ln("   Net is after your cost_control.pricing.")
	}
	p("   Prices: %s\n", analysisPrices(result))
	ln()

	// Savings analysis (if requested)
	if showSavings && result.Savings != nil {
		proj := result.ProjectedCosts
		ln(titleStyle.Render("🎯 CARGOSHIP SAVINGS POTENTIAL"))
		ln(titleStyle.Render("═══════════════════════════════════════════════════════════"))
		ln()

		ln(headerStyle.Render("📦 After migrating to CargoShip (estimated):"))
		p("├─ Chunks:                %s (from %s objects)\n",
			humanize.Comma(int64(proj.EstimatedChunks)),
			humanize.Comma(result.BucketStats.ObjectCount))
		p("├─ Total Size:            %s (same)\n",
			humanize.Bytes(uint64(result.BucketStats.TotalSize)))
		projTotal := atMostProj(proj.TotalMonthlyCostListNet, proj.TotalMonthlyCost)
		p("└─ Projected Monthly Cost: %s%s\n",
			savingsStyle.Render(fmt.Sprintf("$%.2f", projTotal.NetCost)), v.note(projTotal))
		// #2469's review: "(same)" only when it is. The chunks escape the
		// minimum and overhead the bucket's objects pay, and in those classes
		// are billed at their most.
		same := ""
		if sameAmount(listNetOr(proj.StorageCostListNet, proj.StorageCost), listNetOr(cur.StorageCostListNet, cur.StorageCost)) {
			same = " (same)"
		}
		p("   ├─ Storage:            %s%s\n", v.text(atMostProj(proj.StorageCostListNet, proj.StorageCost)), same)
		// #2488: a reduction is a percentage only of a fee paid now, and a
		// higher projection is an increase. It was "1 - projected / now":
		// "-Inf%" when the bucket pays no fee, and negative when it is higher.
		// #2502's review: an increase's figure is a warning, as its note is.
		monitoring, more := changeNote("  ", cur.MonitoringFees, proj.MonitoringFees)
		feeStyle := savingsStyle
		if more {
			feeStyle = warningStyle
		}
		if proj.MonitoringFees > 0 {
			fees := atMostProj(proj.MonitoringFeesListNet, proj.MonitoringFees)
			p("   ├─ Monitoring fees:    %s%s%s\n",
				feeStyle.Render(fmt.Sprintf("$%.2f", fees.NetCost)), v.note(fees),
				monitoring)
		} else {
			p("   ├─ Monitoring fees:    $%.2f%s\n", proj.MonitoringFees, monitoring)
		}
		// Show request costs as FREE when amortized (Issue #170 Phase 2)
		if proj.RequestCosts < 0.01 {
			p("   └─ Request costs:      %s\n", savingsStyle.Render("FREE (amortized)"))
		} else {
			p("   └─ Request costs:      %s\n", cost(proj.RequestCostsListNet, proj.RequestCosts))
		}
		if proj.PerObjectAtMost { // #2469
			ln("   At most: the chunks' sizes are modelled, so each is billed the most S3 can bill it (the 128 KB minimum, the monitoring fee).")
		}
		ln()

		// Savings summary (Issue #170 Phase 2: More compact format). #1397:
		// the saving is net; at list prices it is the list costs' difference.
		atList := func(a pricingpkg.Amount) string {
			if !v.always {
				return ""
			}
			return fmt.Sprintf(" net (%s at list prices)", costs.Dollars(least(a.ListCost, 100)))
		}
		// #2469: the least the savings can be, when a side is a bound
		// (costs.Saving says "at least").
		// #2488: the monthly savings' note is the rule the monitoring
		// fees' is: a negative saving is an increase, not a "reduction".
		// #2502's review: a saving under nothing is "-$X.XX", not "$-X.XX",
		// and the annual savings say an increase is one; their reduction is
		// the monthly line's.
		// #2537: a saving under half a cent is "under $0.01", not "$0.00"
		// (costs.Saving).
		monthly, _ := changeNote(" ", cur.TotalMonthlyCost, cur.TotalMonthlyCost-result.Savings.MonthlySavings)
		p("🎯 %s:  %s%s%s\n",
			savingsStyle.Render("Monthly Savings"),
			savingsStyle.Render(costs.Saving(result.Savings.MonthlySavings, bounded)), atList(result.Savings.MonthlySavingsListNet),
			monthly)
		annual, more := changeNote(" ", cur.TotalAnnualCost, cur.TotalAnnualCost-result.Savings.AnnualSavings)
		if !more {
			annual = ""
		}
		p("📅 %s:   %s%s%s\n",
			savingsStyle.Render("Annual Savings"),
			savingsStyle.Render(costs.Saving(result.Savings.AnnualSavings, bounded)), atList(result.Savings.AnnualSavingsListNet),
			annual)
		ln()

		// Savings breakdown. #2502's review: each the least it can be when
		// the savings are, as the recommendations say. #2537: one under
		// half a cent read "$0.00/month"; it is "under $0.01/month", or
		// under a bound "at least a fraction of a cent/month".
		sv := result.Savings
		if costs.Saves(sv.MonitoringFeeSavings) || costs.Saves(sv.MinimumSizeSavings) {
			ln(headerStyle.Render("📊 Savings Breakdown:"))
			if costs.Saves(sv.MonitoringFeeSavings) {
				p("   Monitoring fees:      %s/month\n", costs.Saving(sv.MonitoringFeeSavings, bounded))
			}
			if costs.Saves(sv.MinimumSizeSavings) {
				p("   Minimum size penalty: %s/month\n", costs.Saving(sv.MinimumSizeSavings, bounded))
			}
			if costs.Saves(sv.RequestCostSavings) {
				p("   Request costs:        %s/month\n", costs.Saving(sv.RequestCostSavings, bounded))
			}
			ln()
		}

		// Migration cost and time (Issue #170 Phase 2: More compact + time estimation)
		if result.MigrationCost != nil {
			p("💰 %s:  %s%s\n",
				headerStyle.Render("One-time Migration Cost"),
				valueStyle.Render(fmt.Sprintf("$%.2f", result.MigrationCost.TotalCost)),
				v.note(listNetOr(result.MigrationCost.TotalCostListNet, result.MigrationCost.TotalCost)))

			// Payback period. #2488: a migration that saves nothing a month
			// doesn't pay back. Its payback was 0, printed as "0.0 hours
			// (IMMEDIATE ROI!)". When the savings are the least they can be
			// (#2469), a payback from them is the longest it can be.
			atMost := ""
			if bounded {
				atMost = "at most "
			}
			// #2502's review: CargoShip has no rates for a custom provider,
			// so its costs are $0 for want of them.
			switch {
			case result.Savings.MonthlySavings <= 0 && result.Provider == costs.ProviderCustom:
				p("⏱️  %s: %s\n",
					headerStyle.Render("Payback Period"),
					warningStyle.Render("not known: CargoShip has no rates for this provider"))
			case result.Savings.MonthlySavings <= 0 && bounded:
				p("⏱️  %s: %s\n",
					headerStyle.Render("Payback Period"),
					warningStyle.Render("not known: the least the monthly savings can be isn't positive"))
			case result.Savings.MonthlySavings <= 0:
				p("⏱️  %s: %s\n",
					headerStyle.Render("Payback Period"),
					warningStyle.Render("none: the monthly savings above aren't positive"))
			case result.Savings.PaybackPeriodDays < 1:
				p("⏱️  %s: %s%s\n",
					headerStyle.Render("Payback Period"), atMost,
					savingsStyle.Render(fmt.Sprintf("%.1f hours (IMMEDIATE ROI!)", most(result.Savings.PaybackPeriodDays*24, 10))))
			case result.Savings.PaybackPeriodDays < 30:
				p("⏱️  %s: %s%s\n",
					headerStyle.Render("Payback Period"), atMost,
					savingsStyle.Render(fmt.Sprintf("%.0f days", most(result.Savings.PaybackPeriodDays, 1))))
			default:
				p("⏱️  %s: %s%s\n",
					headerStyle.Render("Payback Period"), atMost,
					savingsStyle.Render(fmt.Sprintf("%.1f months", most(result.Savings.PaybackPeriodDays/30, 10))))
			}

			// Migration time estimation (Issue #170 Phase 2)
			// Assume 100 MB/s throughput (conservative for S3-to-S3)
			sizeGB := float64(result.BucketStats.TotalSize) / (1024 * 1024 * 1024)
			throughputMBps := 100.0
			estimatedHours := (sizeGB * 1024) / (throughputMBps * 3600)
			if estimatedHours < 1 {
				p("🚀 %s: %s\n",
					headerStyle.Render("Estimated Migration Time"),
					valueStyle.Render(fmt.Sprintf("%.0f minutes", estimatedHours*60)))
			} else if estimatedHours < 24 {
				p("🚀 %s: %s\n",
					headerStyle.Render("Estimated Migration Time"),
					valueStyle.Render(fmt.Sprintf("%.1f hours", estimatedHours)))
			} else {
				p("🚀 %s: %s\n",
					headerStyle.Render("Estimated Migration Time"),
					valueStyle.Render(fmt.Sprintf("%.1f days", estimatedHours/24)))
			}
			ln()
		}
	}

	// Recommendations
	if len(result.Recommendations) > 0 {
		ln(titleStyle.Render("💡 RECOMMENDATIONS"))
		ln(titleStyle.Render("═══════════════════════════════════════════════════════════"))
		ln()
		for _, rec := range result.Recommendations {
			p("   • %s\n", rec)
		}
		ln()
	}

	return nil
}
