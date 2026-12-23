package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/charmbracelet/lipgloss"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

var (
	estimateFormat           string
	estimateStorageClass     string
	showRecommendations      bool
	estimateRegion           string
	useRealTimePricing       bool // deprecated: live pricing is the default (#1391)
	offlinePricing           bool
	showParallelOptimization bool
	estimateMaxPrefixes      int
	showUploadOptimization   bool
	estimateBandwidth        float64
	showComparison           bool // Issue #169: Show chunking benefits comparison
)

// NewEstimateCmd creates the estimate command for cost calculation
func NewEstimateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "estimate <path>",
		Short: "Estimate AWS costs for archiving data",
		Long: `Estimate the cost of archiving data to AWS S3.

This command analyzes the specified directory and provides detailed cost estimates
for different storage classes, including storage, transfer, and request costs.

The headline totals are priced in --storage-class (default STANDARD, upload's
default); the table beside them prices the same data in every class. Sizes are
the uncompressed size of the files: compression is not modelled, so the stored
size, and the bill, is usually lower.

The request cost and the duration are for the objects upload, with its
defaults, would store: the chunks it packs the files into, each one PUT under
16 MiB, else a multipart upload of 64 MiB parts; or, for a small tree it
stores direct, the files, one PUT each.

--storage-class takes STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING,
GLACIER_IR, GLACIER or DEEP_ARCHIVE, in any case, with "-" for "_"
(deep-archive). Any other class is a usage error.

INTELLIGENT_TIERING is priced at its Frequent Access tier, STANDARD's price,
the most it costs: objects S3 moves to its colder tiers cost less. Its
monitoring fee, $0.0025 per 1,000 objects of 128 KB or more a month, is in
--show-comparison only, charged on each file and chunk of that size, from the
scan's sizes.

Prices come from the AWS Price List API (pricing:GetProducts) by default, as
the budget gate's do. --offline-pricing uses the built-in price table instead,
for a run without AWS credentials or network. A price the API doesn't give
(GLACIER's and DEEP_ARCHIVE's GETs, restores, the INTELLIGENT_TIERING
monitoring fee) is priced from the table either way. Each price from the table
is named on stderr, once per storage class and component (storage, requests,
...), with the reason and the date the table was last checked; --format json gives each price's source in
price_sources. --real-time-pricing is deprecated: it is the default.

Costs are net of the config file's contract pricing (cost_control.pricing:
discounts and price_overrides), as the budget gate prices them, with the list
price and the savings beside; --format json gives each total's list_cost,
net_cost and savings in its _list_net object.

--show-comparison compares a naive upload (one object per file) with CargoShip,
stored the way upload would store the tree with its defaults. upload stores a
small tree direct, one object per file, so for one it reports no savings, and
what packing it into chunks with --direct-upload=false would cost. With
--format json, upload_mode is "direct" or "chunked"; for "direct",
chunked_upload_cost is the direct upload's cost and packed_upload_cost the
chunked one.

Examples:
  cargoship estimate ./research-data
  cargoship estimate /data --storage-class glacier --format json
  cargoship estimate /data --storage-class deep-archive
  cargoship estimate . --show-recommendations --region us-west-2
  cargoship estimate ./data --offline-pricing`,
		Args: cobra.ExactArgs(1),
		RunE: runEstimate,
	}

	cmd.Flags().StringVarP(&estimateFormat, "format", "f", "table", "Output format (table, json)")
	cmd.Flags().StringVarP(&estimateStorageClass, "storage-class", "s", string(config.StorageClassStandard),
		"Storage class the headline totals are priced in (STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, GLACIER_IR, GLACIER, DEEP_ARCHIVE)")
	cmd.Flags().BoolVar(&showRecommendations, "show-recommendations", true, "Show cost optimization recommendations")
	cmd.Flags().StringVar(&estimateRegion, "region", "", "AWS region for cost calculation (default: AWS_REGION / profile, else the config file's aws.region, else us-east-1)")
	cmd.Flags().BoolVar(&offlinePricing, "offline-pricing", false, "Price from the built-in table, without calling the AWS Price List API (no credentials needed)")
	cmd.Flags().BoolVar(&useRealTimePricing, "real-time-pricing", true, "Use live AWS pricing (the default)")
	_ = cmd.Flags().MarkDeprecated("real-time-pricing", "live pricing is the default; pass --offline-pricing to price from the built-in table")
	cmd.Flags().BoolVar(&showParallelOptimization, "show-parallel", true, "Show parallel upload optimization recommendations")
	cmd.Flags().IntVar(&estimateMaxPrefixes, "max-prefixes", 0, "Cap on the prefix count the parallel upload analysis recommends (0 = no cap)")
	cmd.Flags().BoolVar(&showUploadOptimization, "show-upload-optimization", true, "Show intelligent upload sizing recommendations")
	cmd.Flags().Float64Var(&estimateBandwidth, "bandwidth", 0, "Network bandwidth in MB/s for the upload-time estimate (0 = not set: the estimate assumes 5 MB/s)")
	cmd.Flags().BoolVar(&showComparison, "show-comparison", false, "Show cost comparison: naive upload vs CargoShip, as upload would store the tree (chunks, or one object per file for a small tree)")

	return cmd
}

func runEstimate(cmd *cobra.Command, args []string) error {
	sourcePath := args[0]

	// #995: an unknown class was priced at the STANDARD default without a
	// word, and "deep-archive" matched nothing.
	storageClass, err := pricingfallback.ParseStorageClass(estimateStorageClass)
	if err != nil {
		return fmt.Errorf("%w: --storage-class: %w", ErrUsage, err)
	}
	// #1463: checked only after the tree had been scanned and priced.
	if estimateFormat != "table" && estimateFormat != "json" {
		return fmt.Errorf("%w: unsupported --format %q (want table or json)", ErrUsage, estimateFormat)
	}
	// #1651: a negative or NaN bandwidth read as not set, and a negative
	// prefix count as automatic.
	if !(estimateBandwidth >= 0) || math.IsInf(estimateBandwidth, 1) {
		return fmt.Errorf("%w: --bandwidth must be 0 (not set) or more MB/s, got %v", ErrUsage, estimateBandwidth)
	}
	if estimateMaxPrefixes < 0 {
		return fmt.Errorf("%w: --max-prefixes must be 0 (no cap) or more, got %d", ErrUsage, estimateMaxPrefixes)
	}

	// Validate path exists
	if _, err := os.Stat(sourcePath); os.IsNotExist(err) {
		return fmt.Errorf("path does not exist: %s", sourcePath)
	}

	// #1529: the objects upload would store, its chunks or, for a tree it
	// stores direct, its files. It was the whole tree as one archive.
	ctx := context.Background()
	plan, err := planUpload(ctx, sourcePath, storageClass)
	if err != nil {
		return fmt.Errorf("failed to analyze directory: %w", err)
	}
	archives, fileCount := plan.objects(), plan.fileCount

	// #1445: an empty tree was estimated at 0 GB, and its 0/0 averages made
	// --format json fail on NaN.
	if fileCount == 0 {
		// #894: a notice, not a result, so it never lands in --format json's stdout.
		w := io.Writer(termsafe.Stdout())
		if estimateFormat == "json" {
			w = termsafe.Stderr()
		}
		if plan.nothing != nil {
			_, _ = fmt.Fprintf(w, "No files found to archive: %v\n", plan.nothing)
		} else {
			_, _ = fmt.Fprintln(w, "No files found to archive")
		}
		if estimateFormat == "json" {
			// #2320: a document of zeros. stdout was empty, which a JSON
			// reader fails on.
			return outputJSON(emptyEstimate(resolveRegion(ctx, estimateRegion), storageClass), nil, nil, nil)
		}
		return nil
	}

	// #1391: live pricing is the default; --offline-pricing (or the deprecated
	// --real-time-pricing=false) prices from the built-in table.
	offline, err := estimateOffline(cmd)
	if err != nil {
		return err
	}

	// #986: price in --region, else AWS_REGION / the profile's region.
	region := resolveRegion(context.Background(), estimateRegion)
	var calculator *costs.Calculator
	if offline {
		calculator = costs.NewOfflineCalculator(region)
	} else {
		calculator = createCalculatorWithRealTimePricing(context.Background(), "", region)
	}
	// #1391: each price taken from the built-in table says so on stderr, with
	// the class, the reason and the table's age, once per class, component
	// and reason.
	calculator.WarnFallbacks(pricingfallback.NewNotifier(cmd.ErrOrStderr(), time.Now).Warn)
	// #1391: net of the config file's contract pricing, as the budget gate
	// prices, with each total's list price beside it.
	contract := userContract()
	calculator.WithContract(contract)

	// Issue #169: Show comparison if requested
	var comparison *comparisonResult
	if showComparison {
		// Calculate comparison, with the chunks upload would pack the files
		// into (#1529), not 100 files a chunk.
		totalSizeGB := float64(plan.totalBytes) / (1024 * 1024 * 1024)
		// #2444, #2469: each file and chunk billed by its size, from the
		// scan's: INTELLIGENT_TIERING's monitoring fee on each of 128 KB or
		// more, and the 128 KB minimum on each smaller one, not on all or
		// none by their average size.
		est, err := calculator.EstimateWithComparisonOfSizes(ctx, fileCount, len(plan.chunks), totalSizeGB, storageClass,
			plan.sizes())
		if err != nil {
			return fmt.Errorf("failed to calculate comparison: %w", err)
		}
		// #1310: upload stores a small tree direct, one object per file, so
		// it saves nothing over a naive upload: the pipeline's own choice,
		// with upload's defaults, rather than assume chunks.
		comparison = newComparisonResult(est, plan.direct)
	}

	// #1529: every object's requests: a PutObject a file for a direct upload,
	// and for chunks a PutObject or a multipart upload of 64 MiB parts.
	priceUpload := calculator.EstimateArchives
	if plan.direct {
		priceUpload = calculator.EstimateDirectFiles
	}
	estimate, err := priceUpload(ctx, archives)
	if err != nil {
		return fmt.Errorf("failed to calculate costs: %w", err)
	}

	// Generate parallel upload optimization if requested
	var parallelOpt *s3.PrefixOptimization
	if showParallelOptimization {
		parallelOpt = generateParallelOptimization(archives)
	}

	// Generate upload optimization recommendations if requested
	var uploadOpt *s3.UploadRecommendations
	if showUploadOptimization {
		uploadOpt = generateUploadOptimization(archives)
	}

	// Output results
	switch estimateFormat {
	case "json":
		return outputJSON(estimate, parallelOpt, uploadOpt, comparison)
	case "table":
		return outputTable(estimate, parallelOpt, uploadOpt, comparison, sourcePath)
	default:
		return fmt.Errorf("unsupported format: %s", estimateFormat)
	}
}

// uploadScannerWorkers is the scanner workers upload runs with.
const uploadScannerWorkers = 4

// uploadPlan is what upload, with its defaults, would store for a tree
// (#1529): the chunks its scanner packs the files into and, when upload would
// store the files direct (one object each), the files.
type uploadPlan struct {
	chunks     []s3.Archive // the chunks, in chunk order
	files      []s3.Archive // the files, by path; set only when direct
	direct     bool
	fileCount  int
	totalBytes int64
	// smallFiles are the files under 128 KB, which STANDARD_IA, ONEZONE_IA
	// and GLACIER_IR bill at 128 KB and INTELLIGENT_TIERING doesn't monitor,
	// stored one object each (#2444, #2469).
	smallFiles pricingfallback.SmallObjects
	// nothing is set when the tree holds only entries upload skips (symbolic
	// links, FIFOs, sockets, devices), so it would store nothing.
	nothing *manifest.NothingToUploadError
}

// sizes is, of p's files and of its chunks, those under 128 KB, by their
// sizes (#2444, #2469).
func (p *uploadPlan) sizes() costs.ComparisonSizes {
	sizes := costs.ComparisonSizes{Files: p.smallFiles}
	for _, c := range p.chunks {
		sizes.Chunks.Add(c.Size)
	}
	return sizes
}

// objects is what the upload stores: its files when direct, else its chunks.
func (p *uploadPlan) objects() []s3.Archive {
	if p.direct {
		return p.files
	}
	return p.chunks
}

// planUpload works out what upload would store for sourcePath, each object in
// storageClass, by asking the pipeline as upload would: its direct-mode choice
// (pipeline.PlanDirectUpload, #1310), and its scanner, which walks the tree
// and packs the files into the chunks upload sends (#1529). Each size is the
// files' uncompressed size: compression is not modelled (#995). The estimate
// used to price the tree as one archive, so one PUT, whatever the tree. A tree
// upload would refuse (a name that isn't valid UTF-8, #1003) is an error.
func planUpload(ctx context.Context, sourcePath string, storageClass config.StorageClass) (*uploadPlan, error) {
	direct, err := pipeline.PlanDirectUpload(ctx, pipeline.DefaultUploadConfig(), sourcePath)
	if err != nil {
		return nil, fmt.Errorf("work out how upload would store %s: %w", sourcePath, err)
	}
	jobs := make(chan *pipeline.Job, 64)
	scanner, err := pipeline.NewScannerStage(&pipeline.ScannerConfig{RootPath: sourcePath, Workers: uploadScannerWorkers}, jobs, nil)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", sourcePath, err)
	}
	if err := scanner.Start(ctx); err != nil {
		return nil, fmt.Errorf("scan %s: %w", sourcePath, err)
	}
	plan := &uploadPlan{direct: direct}
	ids := map[string]int{}
	for job := range jobs {
		chunk := job.Chunk
		key := fmt.Sprintf("chunk-%d.tar.zst", chunk.ID)
		ids[key] = chunk.ID
		plan.chunks = append(plan.chunks, estimateArchive(key, chunk.TotalSize, storageClass, "zstd"))
		plan.fileCount += len(chunk.Files)
		plan.totalBytes += chunk.TotalSize
		for _, f := range chunk.Files {
			plan.smallFiles.Add(f.Size)
		}
		if direct {
			for _, f := range chunk.Files {
				plan.files = append(plan.files, estimateArchive(f.Path, f.Size, storageClass, ""))
			}
		}
	}
	if err := scanner.Stop(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", sourcePath, err)
	}
	if err := scanner.Error(); err != nil {
		var nothing *manifest.NothingToUploadError
		if !errors.As(err, &nothing) {
			return nil, fmt.Errorf("scan %s as upload would: %w", sourcePath, err)
		}
		plan.nothing = nothing
	}
	// The scanner's batches finish in any order.
	sort.Slice(plan.chunks, func(i, j int) bool { return ids[plan.chunks[i].Key] < ids[plan.chunks[j].Key] })
	sort.Slice(plan.files, func(i, j int) bool { return plan.files[i].Key < plan.files[j].Key })
	return plan, nil
}

// estimateArchive is an object of size bytes at key, in storageClass, as the
// estimate prices it: a year's retention, its access pattern unknown.
func estimateArchive(key string, size int64, storageClass config.StorageClass, compression string) s3.Archive {
	return s3.Archive{
		Key:             key,
		Size:            size,
		StorageClass:    storageClass,
		OriginalSize:    size,
		CompressionType: compression,
		AccessPattern:   "unknown",
		RetentionDays:   365,
	}
}

// estimateOffline reports whether estimate prices from the built-in table:
// with --offline-pricing, or the deprecated --real-time-pricing=false. Both
// --offline-pricing and --real-time-pricing is a usage error.
func estimateOffline(cmd *cobra.Command) (bool, error) {
	realTimeSet := cmd.Flags().Changed("real-time-pricing")
	if offlinePricing && realTimeSet && useRealTimePricing {
		return false, fmt.Errorf("%w: --offline-pricing and --real-time-pricing contradict each other; pass one", ErrUsage)
	}
	return offlinePricing || (realTimeSet && !useRealTimePricing), nil
}

// newLivePricingClient returns the AWS Price List client that estimate,
// analyze and the dashboard's storage analysis price with, for AWS profile
// profile ("" for the default chain; the config file's aws.profile when the
// environment names none, #989). Tests replace it, so that no test calls the
// real API.
var newLivePricingClient = func(ctx context.Context, profile string) (pricingpkg.PricingClient, error) {
	cfg, err := loadAWSConfigForProfile(ctx, profile, "", "")
	if err != nil {
		return nil, err
	}
	cfg = cfg.Copy()
	cfg.Region = "us-east-1" // the Price List API's endpoint
	return pricing.NewFromConfig(cfg), nil
}

// livePricing is the AWS Price List service for profile (see
// newLivePricingClient). When no client can be made (the AWS config doesn't
// load), every lookup fails with that error, so each price is the built-in
// table's and its warning says why (#1391).
func livePricing(ctx context.Context, profile string) *pricingpkg.Service {
	client, err := newLivePricingClient(ctx, profile)
	if err != nil {
		client = unavailablePricing{err: fmt.Errorf("load the AWS config: %w", err)}
	}
	return pricingpkg.NewService(client)
}

// createCalculatorWithRealTimePricing creates a calculator for region priced
// live from the AWS Price List API, as profile's credentials allow, and from
// the built-in table where it can't be (#1391).
func createCalculatorWithRealTimePricing(ctx context.Context, profile, region string) *costs.Calculator {
	return costs.NewCalculatorWithPricing(region, livePricing(ctx, profile))
}

// unavailablePricing is a Price List client that can't be made: every call
// fails with err.
type unavailablePricing struct{ err error }

// GetProducts returns u.err.
func (u unavailablePricing) GetProducts(context.Context, *pricing.GetProductsInput, ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	return nil, u.err
}

// priceSourceSummary says where an estimate's prices came from, for its text
// output (#1391): live, the built-in table and its age, or both.
func priceSourceSummary(sources pricingfallback.Sources) string {
	live, table, custom := 0, 0, 0
	for _, keys := range sources {
		for _, src := range keys {
			switch src {
			case pricingfallback.SourceTable:
				table++
			case pricingfallback.SourceCustom:
				custom++
			default:
				live++
			}
		}
	}
	age := fmt.Sprintf("CargoShip's built-in table (verified %s, %d days old)", pricingfallback.VerifiedOn, pricingfallback.AgeDays(time.Now()))
	var s string
	switch {
	case table == 0 && live == 0:
		return "your cost_control.pricing.price_overrides"
	case table == 0:
		s = "live, from the AWS Price List"
	case live == 0:
		s = age
	default:
		s = fmt.Sprintf("live, from the AWS Price List, and %d from %s", table, age)
	}
	// #1391: a price override is the user's, neither live nor the table's.
	if custom > 0 {
		s += fmt.Sprintf("; %d from your cost_control.pricing.price_overrides", custom)
	}
	return s
}

// generateParallelOptimization creates parallel upload recommendations
func generateParallelOptimization(archives []s3.Archive) *s3.PrefixOptimization {
	// Create a temporary parallel uploader for optimization analysis
	parallelConfig := s3.ParallelConfig{
		MaxPrefixes:        estimateMaxPrefixes,
		PrefixPattern:      "hash", // Default for analysis
		LoadBalancing:      "least_loaded",
		PrefixOptimization: true,
	}

	// Create minimal transporter for analysis (not used for actual upload)
	uploader := s3.NewParallelUploader(nil, parallelConfig)

	return capPrefixes(uploader.OptimizePrefixDistribution(archives), estimateMaxPrefixes)
}

// capPrefixes caps opt's recommended prefix count at maxPrefixes, the
// --max-prefixes of estimate, when it is above 0, and the concurrency
// recommended with it (#2621). OptimizePrefixDistribution doesn't read
// ParallelConfig.MaxPrefixes, which NewParallelUploader sets to 4 when it is
// 0, so the flag was validated and then ignored.
func capPrefixes(opt *s3.PrefixOptimization, maxPrefixes int) *s3.PrefixOptimization {
	if opt == nil || maxPrefixes <= 0 || opt.RecommendedPrefixes <= maxPrefixes {
		return opt
	}
	opt.RecommendedPrefixes = maxPrefixes
	opt.RecommendedConcurrency = min(maxPrefixes*3, 16)
	return opt
}

// generateUploadOptimization creates intelligent upload sizing recommendations
// for the objects upload would store: the chunk size and concurrency for the
// largest, and the estimated duration of them all (#1529: it was the first
// archive's alone).
func generateUploadOptimization(archives []s3.Archive) *s3.UploadRecommendations {
	if len(archives) == 0 {
		return nil
	}

	archive := archives[0]
	var total int64
	for _, a := range archives {
		total += a.Size
		if a.Size > archive.Size {
			archive = a
		}
	}

	// Create adaptive uploader for analysis
	adaptiveConfig := s3.AdaptiveConfig{
		MinChunkSize:                  5 * 1024 * 1024,   // 5MB
		MaxChunkSize:                  100 * 1024 * 1024, // 100MB
		MaxConcurrency:                10,
		EnableContentTypeOptimization: true,
	}

	adaptiveUploader := s3.NewAdaptiveUploader(nil, adaptiveConfig)

	// Simulate network conditions if bandwidth provided
	if estimateBandwidth > 0 {
		sample := s3.NetworkSample{
			Timestamp: time.Now(),
			Bandwidth: estimateBandwidth,
			Latency:   100 * time.Millisecond, // Default assumption
			Success:   true,
		}
		adaptiveUploader.RecordNetworkSample(sample)
	}

	// Get recommendations for the largest archive, and time every one.
	rec := adaptiveUploader.GetRecommendations(archive.Size, "application/octet-stream")
	rec.EstimatedDuration = 0
	for _, a := range archives {
		rec.EstimatedDuration += adaptiveUploader.GetRecommendations(a.Size, "application/octet-stream").EstimatedDuration
	}
	if len(archives) > 1 {
		rec.Reasoning += fmt.Sprintf(" The duration is for all %d objects, %s.", len(archives), humanize.IBytes(uint64(total)))
	}
	if estimateBandwidth <= 0 {
		// #1449: with no sample the condition read "poor", from a bandwidth of
		// 0 that nothing measured.
		rec.NetworkCondition = "not measured"
	}
	return rec
}

// listNetOr is a, or net at list and net when a is unset: an estimate built
// without list prices (#1391).
func listNetOr(a pricingpkg.Amount, net float64) pricingpkg.Amount {
	if a == (pricingpkg.Amount{}) {
		return pricingpkg.NewAmount(net, net)
	}
	return a
}

// comparisonResult is --show-comparison's result: the calculator's naive vs
// chunked comparison, repriced for how upload would store the tree (#1310).
type comparisonResult struct {
	*costs.ComparisonEstimate
	// direct is set when upload would store the tree direct, one object per
	// file. CargoShip's cost is then the naive cost, with no savings, and
	// packed is what packing the files into chunks (--direct-upload=false)
	// would cost instead.
	direct bool
	packed *costs.CostEstimate
}

// newComparisonResult reprices est for a tree upload stores direct: one
// object per file is the naive layout, so it costs the naive price and saves
// nothing. For a chunked tree est is unchanged.
func newComparisonResult(est *costs.ComparisonEstimate, direct bool) *comparisonResult {
	if !direct {
		return &comparisonResult{ComparisonEstimate: est}
	}
	d := *est
	d.ChunkedUploadCost = est.NaiveUploadCost
	d.SavingsBreakdown = costs.SavingsBreakdown{}
	d.FileStats.EstimatedChunks = 0
	d.Recommendations = nil // they are chunking's benefits
	return &comparisonResult{ComparisonEstimate: &d, direct: true, packed: est.ChunkedUploadCost}
}

// mode names how upload would store the tree, for --format json.
func (r *comparisonResult) mode() string {
	if r.direct {
		return "direct"
	}
	return "chunked"
}

// emptyEstimate is the estimate of a tree with no files to store (#2320):
// every cost and count 0, in region and class, and no recommendations. It
// prices nothing, so it asks no price list for a price.
func emptyEstimate(region string, class config.StorageClass) *costs.CostEstimate {
	return &costs.CostEstimate{
		StorageClass:        class,
		Recommendations:     []costs.Recommendation{},
		Region:              region,
		CalculatedAt:        time.Now(),
		StorageCostsListNet: map[string]pricingpkg.Amount{},
	}
}

func outputJSON(estimate *costs.CostEstimate, parallelOpt *s3.PrefixOptimization, uploadOpt *s3.UploadRecommendations, comparison *comparisonResult) error {
	// #2621: --show-recommendations=false left them in the JSON, though the
	// table leaves them out. A copy, so the caller's estimate keeps them.
	if !showRecommendations && estimate != nil {
		shown := *estimate
		shown.Recommendations = []costs.Recommendation{}
		estimate = &shown
	}
	output := map[string]interface{}{
		"cost_estimate": estimate,
		// #995: every size and cost is for the uncompressed data.
		"size_basis": "uncompressed",
	}

	if parallelOpt != nil {
		output["parallel_optimization"] = parallelOpt
	}

	if uploadOpt != nil {
		output["upload_optimization"] = uploadOpt
	}

	// Issue #169: Include comparison if available
	if comparison != nil {
		output["cost_comparison"] = comparison.ComparisonEstimate
		// #1310: for "direct", chunked_upload_cost is the direct upload's
		// (the naive) cost, and packed_upload_cost what chunks would cost.
		output["upload_mode"] = comparison.mode()
		if comparison.packed != nil {
			output["packed_upload_cost"] = comparison.packed
		}
	}

	encoder := json.NewEncoder(termsafe.Stdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(output)
}

func outputTable(estimate *costs.CostEstimate, parallelOpt *s3.PrefixOptimization, uploadOpt *s3.UploadRecommendations, comparison *comparisonResult, sourcePath string) error {
	// Header
	headerStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("12")). // Blue
		MarginBottom(1)

	// #2815: the path is made terminal-safe before it is styled.
	_, _ = fmt.Fprintln(rawStdout(), styled(headerStyle, fmt.Sprintf("📊 Cost Estimate for %s (%.1f GB uncompressed)",
		sourcePath, estimate.TotalSizeGB)))

	// #1391: the costs are net of the contract pricing. With a contract, or
	// any savings, the list price and the savings show beside them.
	v := newListNetView(contractConfigured(), 2, estimate.TotalMonthlyCostListNet, estimate.TotalUploadCostListNet)

	// Storage costs table
	termsafe.Println("\n💾 Monthly Storage Costs by Class (uncompressed size):")
	if v.always {
		termsafe.Printf("%-20s %12s %12s %12s %12s %12s\n", "Storage Class", "Monthly Net", "Annual Net", "Net per GB", "Monthly List", "Savings")
		termsafe.Println(strings.Repeat("-", 86))
	} else {
		termsafe.Printf("%-20s %12s %12s %12s\n", "Storage Class", "Monthly Cost", "Annual Cost", "Cost per GB")
		termsafe.Println(strings.Repeat("-", 60))
	}

	storageOptions := []struct {
		name  string
		class config.StorageClass
	}{
		{"Standard", config.StorageClassStandard},
		{"Standard-IA", config.StorageClassStandardIA},
		{"One Zone-IA", config.StorageClassOneZoneIA},
		{"Intelligent Tiering", config.StorageClassIntelligentTiering},
		{"Glacier IR", config.StorageClassGlacierIR},
		{"Glacier", config.StorageClassGlacier},
		{"Deep Archive", config.StorageClassDeepArchive},
	}

	for _, option := range storageOptions {
		monthly := estimate.StorageCosts.For(option.class)
		perGB := "-"
		if estimate.TotalSizeGB > 0 {
			perGB = fmt.Sprintf("$%.4f", monthly/estimate.TotalSizeGB)
		}
		marker := ""
		if option.class == estimate.StorageClass {
			marker = "  <- --storage-class"
		}

		if v.always {
			ln := estimate.StorageCostsListNet[strings.ToLower(string(option.class))]
			termsafe.Printf("%-20s %12s %12s %12s %12s %12s%s\n",
				option.name,
				fmt.Sprintf("$%.2f", monthly),
				fmt.Sprintf("$%.2f", monthly*12),
				perGB,
				fmt.Sprintf("$%.2f", ln.ListCost),
				fmt.Sprintf("$%.2f", ln.Savings),
				marker,
			)
			continue
		}
		termsafe.Printf("%-20s %12s %12s %12s%s\n",
			option.name,
			fmt.Sprintf("$%.2f", monthly),
			fmt.Sprintf("$%.2f", monthly*12),
			perGB,
			marker,
		)
	}

	// #2444: what the INTELLIGENT_TIERING row is, an upper bound.
	termsafe.Printf("%s is priced at its Frequent Access tier, STANDARD's price, the most it costs: objects S3 moves\n"+
		"to its colder tiers cost less. Its monitoring fee isn't in this table; --show-comparison counts it.\n",
		config.StorageClassIntelligentTiering)

	// Transfer + request costs. #451: S3 data transfer IN is free, so upload
	// incurs no transfer charge — the one-time upload cost is the PUT requests.
	termsafe.Printf("\n🌐 Upload Data Transfer: $%.2f (S3 ingress is free)\n", estimate.TransferCosts.For(estimate.StorageClass))
	termsafe.Printf("📋 Request Costs: %s (one-time, %d requests)\n", v.text(listNetOr(estimate.TotalUploadCostListNet, estimate.TotalUploadCost)),
		estimate.UploadRequests)

	// Summary. #995: priced in --storage-class; it was the cheapest of four
	// classes whatever the flag said.
	termsafe.Printf("\n📈 Cost Summary (%s, uncompressed size):\n", estimate.StorageClass)
	summaryRow := func(name string, a pricingpkg.Amount) {
		if v.always {
			termsafe.Printf("%-30s %12s %12s %12s\n", name, fmt.Sprintf("$%.2f", a.NetCost), fmt.Sprintf("$%.2f", a.ListCost), fmt.Sprintf("$%.2f", a.Savings))
			return
		}
		termsafe.Printf("%-30s %12s\n", name, fmt.Sprintf("$%.2f", a.NetCost))
	}
	if v.always {
		termsafe.Printf("%-30s %12s %12s %12s\n", "Cost Type", "Net", "List", "Savings")
		termsafe.Println(strings.Repeat("-", 71))
	} else {
		termsafe.Printf("%-30s %12s\n", "Cost Type", "Amount")
		termsafe.Println(strings.Repeat("-", 45))
	}
	summaryRow("Upload Cost (one-time)", listNetOr(estimate.TotalUploadCostListNet, estimate.TotalUploadCost))
	summaryRow(fmt.Sprintf("Monthly Storage (%s)", estimate.StorageClass), listNetOr(estimate.TotalMonthlyCostListNet, estimate.TotalMonthlyCost))
	summaryRow("Annual Storage (projected)", listNetOr(estimate.TotalAnnualCostListNet, estimate.TotalAnnualCost))
	if v.always {
		termsafe.Print(discountsLine("   ", estimate.DiscountsApplied))
		termsafe.Println("   Net is after your cost_control.pricing; budgets are enforced on net.")
	}
	termsafe.Println("   Compression is not modelled: these are for the uncompressed size, so the")
	termsafe.Println("   stored size, and the bill, is usually lower.")

	// Recommendations
	if showRecommendations && len(estimate.Recommendations) > 0 {
		termsafe.Println("\n💡 Optimization Recommendations:")
		for i, rec := range estimate.Recommendations {
			impactIcon := "🔸"
			switch rec.Impact {
			case "high":
				impactIcon = "🔴"
			case "medium":
				impactIcon = "🟡"
			case "low":
				impactIcon = "🟢"
			}

			termsafe.Printf("%s %d. %s\n", impactIcon, i+1, rec.Description)
			termsafe.Printf("   💰 Estimated savings: $%.2f/month (%.0f%% confidence)\n",
				rec.EstimatedSavings, rec.Confidence*100)
		}

		totalSavings := 0.0
		for _, rec := range estimate.Recommendations {
			totalSavings += rec.EstimatedSavings
		}

		if totalSavings > 0 {
			termsafe.Printf("\n🎯 Total potential savings: $%.2f/month ($%.2f/year)\n",
				totalSavings, totalSavings*12)
		}
	}

	// Parallel Upload Optimization
	if parallelOpt != nil {
		termsafe.Println("\n🚀 Parallel Upload Optimization:")
		termsafe.Printf("   Recommended Prefixes: %d\n", parallelOpt.RecommendedPrefixes)
		termsafe.Printf("   Recommended Concurrency: %d\n", parallelOpt.RecommendedConcurrency)
		termsafe.Printf("   Optimal Pattern: %s\n", parallelOpt.OptimalPattern)
		termsafe.Printf("   Size Variation: %.2f%%\n", parallelOpt.SizeVariation*100)

		if parallelOpt.RecommendedPrefixes > 1 {
			estimatedSpeedup := float64(parallelOpt.RecommendedPrefixes) * 0.8 // Conservative estimate
			termsafe.Printf("   Estimated Speedup: %.1fx\n", estimatedSpeedup)
		}
	}

	// Upload Optimization
	if uploadOpt != nil {
		termsafe.Println("\n⚡ Intelligent Upload Optimization:")
		termsafe.Printf("   Optimal Chunk Size: %.1f MB\n", float64(uploadOpt.OptimalChunkSize)/(1024*1024))
		termsafe.Printf("   Optimal Concurrency: %d\n", uploadOpt.OptimalConcurrency)
		// #1449: the condition and the confidence are shown only for a
		// --bandwidth given. Without one nothing is measured, and they read
		// "poor" and 0%.
		if estimateBandwidth > 0 {
			termsafe.Printf("   Network Condition: %s (from --bandwidth)\n", uploadOpt.NetworkCondition)
			termsafe.Printf("   Estimated Duration: %v\n", uploadOpt.EstimatedDuration.Round(time.Second))
			termsafe.Printf("   Confidence Level: %.0f%%\n", uploadOpt.ConfidenceLevel*100)
		} else {
			termsafe.Printf("   Estimated Duration: %v (assumes 5 MB/s; --bandwidth sets your link's)\n",
				uploadOpt.EstimatedDuration.Round(time.Second))
		}
		termsafe.Printf("   📝 %s\n", uploadOpt.Reasoning)
	}

	// Metadata
	termsafe.Printf("\n📋 Analysis Details:\n")
	termsafe.Printf("   Region: %s\n", estimate.Region)
	termsafe.Printf("   Total Size: %s (uncompressed)\n", humanize.Bytes(uint64(estimate.TotalSizeGB*1024*1024*1024)))
	termsafe.Printf("   Storage Class: %s\n", estimate.StorageClass)
	// #1529: the objects upload would store, each priced.
	switch estimate.UploadMode {
	case costs.UploadModeDirect:
		termsafe.Printf("   Objects: %d (upload stores this tree direct, one object per file)\n", estimate.ArchiveCount)
	case costs.UploadModeChunked:
		termsafe.Printf("   Objects: %d (the chunks upload packs the files into)\n", estimate.ArchiveCount)
	default:
		termsafe.Printf("   Archives: %d\n", estimate.ArchiveCount)
	}
	termsafe.Printf("   Calculated: %s\n", estimate.CalculatedAt.Format("2006-01-02 15:04:05 MST"))
	termsafe.Printf("   Prices: %s\n", priceSourceSummary(estimate.PriceSources))

	// Issue #169: Show cost comparison if available
	if comparison != nil {
		termsafe.Println("\n═══════════════════════════════════════════════════════════")
		if comparison.direct {
			termsafe.Println("💰 COST COMPARISON: Naive Upload vs CargoShip")
		} else {
			termsafe.Println("💰 COST COMPARISON: Naive Upload vs CargoShip Chunking")
		}
		termsafe.Println("═══════════════════════════════════════════════════════════")

		// File statistics
		termsafe.Printf("\n📊 File Statistics:\n")
		termsafe.Printf("   Total Files:        %s\n", humanize.Comma(int64(comparison.FileStats.TotalFiles)))
		termsafe.Printf("   Total Size:         %.2f GB\n", comparison.FileStats.TotalSizeGB)
		termsafe.Printf("   Average File Size:  %.2f KB\n", comparison.FileStats.AverageFileSizeKB)
		if comparison.direct {
			termsafe.Printf("   Upload Mode:        %s\n", manifest.DirectStorageLabel)
		} else {
			termsafe.Printf("   Upload Mode:        chunked (files packed into chunks)\n")
			termsafe.Printf("   Estimated Chunks:   %d\n", comparison.FileStats.EstimatedChunks)
		}

		// Naive upload costs
		termsafe.Println("\n📤 Naive Upload (Individual Files):")
		termsafe.Printf("   Storage Cost:       $%.2f/month\n", comparison.NaiveUploadCost.TotalMonthlyCost)
		termsafe.Printf("   Request Cost:       $%.2f (one-time)\n", comparison.NaiveUploadCost.TotalUploadCost)
		// #2522: this was the month's cost and the one-time requests', as a
		// cost a month.
		termsafe.Printf("   First-Year Cost:    $%.2f (12 months and the one-time requests)\n", firstYear(comparison.NaiveUploadCost))

		// CargoShip costs, as upload would store the tree
		if comparison.direct {
			termsafe.Println("\n📦 CargoShip (direct upload, one object per file):")
		} else {
			termsafe.Println("\n📦 CargoShip (Chunked Archives):")
		}
		termsafe.Printf("   Storage Cost:       $%.2f/month\n", comparison.ChunkedUploadCost.TotalMonthlyCost)
		termsafe.Printf("   Request Cost:       $%.2f (one-time)\n", comparison.ChunkedUploadCost.TotalUploadCost)
		termsafe.Printf("   First-Year Cost:    $%.2f (12 months and the one-time requests)\n", firstYear(comparison.ChunkedUploadCost))
	}
	if comparison != nil && comparison.direct {
		// #1310: this promised the chunking savings for a tree upload stores
		// one object per file, as a naive upload does.
		termsafe.Println("\n💵 No savings: upload stores this tree direct, one object per file, as a naive upload does;")
		termsafe.Println("   it does that by default for a small tree.")
		termsafe.Printf("   💡 upload --direct-upload=false packs the files into chunks instead: $%.2f/month storage, $%.2f one-time requests.\n",
			comparison.packed.TotalMonthlyCost, comparison.packed.TotalUploadCost)
	} else if comparison != nil {
		// Savings breakdown. #2537: a saving under half a cent read "$0.00",
		// as if nothing were saved; it is "under $0.01" (costs.Saving). Each
		// line appears for a saving costs.Saves says is one: a residue of a
		// billionth of a cent isn't.
		sb := comparison.SavingsBreakdown
		bounded := comparison.PerObjectBounded
		termsafe.Println("\n💵 Savings Breakdown:")
		if costs.Saves(sb.MinimumSizePenaltySaved) {
			termsafe.Printf("   Minimum Size Penalty Eliminated: %s/month\n", costs.Saving(sb.MinimumSizePenaltySaved, bounded))
		}
		if costs.Saves(sb.RequestCostSaved) {
			termsafe.Printf("   PUT Request Cost Savings:         %s (one-time, %s)\n",
				costs.Saving(sb.RequestCostSaved, false), requestsSaved(sb.PutRequestsSaved, true))
		} else if costs.Saves(-sb.RequestCostSaved) {
			// #2522: the monthly savings have no upload in them, so an
			// upload that costs more is shown here. A chunk sent in parts
			// needs more requests than a file sent in one.
			termsafe.Printf("   PUT Request Cost Increase:        %s (one-time, %s)\n",
				costs.Saving(-sb.RequestCostSaved, false), requestsSaved(sb.PutRequestsSaved, false))
		}
		// Issue #169 Phase 2: Show GET and LIST request savings
		if costs.Saves(sb.GetRequestCostSaved) {
			termsafe.Printf("   GET Request Cost Savings:         %s/month (%s requests reduced)\n",
				costs.Saving(sb.GetRequestCostSaved, false), humanize.Comma(int64(sb.GetRequestsSaved)))
		}
		if costs.Saves(sb.ListRequestCostSaved) {
			termsafe.Printf("   LIST Request Cost Savings:        %s/month (%s requests reduced)\n",
				costs.Saving(sb.ListRequestCostSaved, false), humanize.Comma(int64(sb.ListRequestsSaved)))
		}
		if costs.Saves(sb.MonitoringCostSaved) {
			termsafe.Printf("   Monitoring Cost Savings:          %s/month\n", costs.Saving(sb.MonitoringCostSaved, bounded))
		}
		// #2544's review, P2: the GET and LIST savings are of an access
		// pattern the comparison assumes, so the totals leave them out, and
		// read as if they had them in.
		if costs.Saves(sb.GetRequestCostSaved) || costs.Saves(sb.ListRequestCostSaved) {
			termsafe.Println("   GET and LIST assume a tenth of the objects read, and each listed, a month; they aren't in the totals.")
		}

		// #2503: the rule analyze's is (#2488). A chunked layout that costs
		// more is an increase; it was a negative "reduction". The note is
		// taken of the naive cost the savings are of. With each side's
		// per-object charges a bound (#2469), the savings are the least they
		// can be.
		// As analyze's (#2502's review), a lower bound rounds down, and a
		// saving under nothing is "-$X.XX", not "$-X.XX" or "$-0.00".
		// #2522: the monthly savings are of the monthly cost, with no
		// upload in them, and the annual savings of the first year's cost,
		// the upload's requests in it once. The monthly savings had the
		// upload's in them, and the annual savings were 12 of them, so the
		// upload was saved 12 times. Each year after the first saves 12
		// months.
		// #2537: a saving under half a cent is "under $0.01", as the
		// breakdown's are: 485 files in 2 chunks of INTELLIGENT_TIERING read
		// "$0.00 (1.2% reduction)".
		monthly, annual := sb.TotalMonthlySavings, sb.AnnualSavings
		naiveMonthly, naiveYear := comparison.NaiveUploadCost.TotalMonthlyCost, firstYear(comparison.NaiveUploadCost)
		termsafe.Printf("\n🎯 Total Monthly Savings:  %s%s\n", costs.Saving(monthly, bounded), changeNoteOf(naiveMonthly, monthly, bounded))
		termsafe.Printf("📅 Annual Savings:         %s the first year%s, then %s a year\n", costs.Saving(annual, bounded),
			changeNoteOf(naiveYear, annual, bounded), afterFirstYear(12*monthly, bounded))

		// Recommendations
		if len(comparison.Recommendations) > 0 {
			termsafe.Println("\n💡 Key Benefits:")
			for _, rec := range comparison.Recommendations {
				termsafe.Printf("   %s\n", rec)
			}
		}
	}

	if comparison != nil {
		// Issue #169 Phase 3: Show TCO scenarios for archive tiers
		if len(comparison.TCOScenarios) > 0 {
			termsafe.Println("\n═══════════════════════════════════════════════════════════")
			termsafe.Println("📊 TOTAL COST OF OWNERSHIP (TCO) SCENARIOS")
			termsafe.Println("═══════════════════════════════════════════════════════════")
			termsafe.Println("\nArchive tiers (Glacier, Deep Archive) have restore costs and access patterns")
			termsafe.Println("that affect Total Cost of Ownership. Here are common usage scenarios:")
			termsafe.Println()

			for i, scenario := range comparison.TCOScenarios {
				termsafe.Printf("%d. %s\n", i+1, scenario.Name)
				termsafe.Printf("   Description:   %s\n", scenario.Description)
				termsafe.Printf("   Retrievals:    %dx/year (%.0f%% of data each time)\n",
					scenario.RetrievalsPerYear, scenario.RetrievalPercentage*100)
				if scenario.RestoreTier != "N/A" {
					termsafe.Printf("   Restore Tier:  %s\n", scenario.RestoreTier)
				}
				termsafe.Println("\n   Cost Breakdown:")
				termsafe.Printf("      Storage:    $%.2f/year\n", scenario.StorageCost)
				termsafe.Printf("      Upload:     $%.2f (one-time)\n", scenario.UploadCost)
				if scenario.RetrievalCost > 0 {
					termsafe.Printf("      Retrieval:  $%.2f/year\n", scenario.RetrievalCost)
				}
				if scenario.MonitoringCost > 0 {
					termsafe.Printf("      Monitoring: $%.2f/year\n", scenario.MonitoringCost)
				}
				termsafe.Printf("      ────────────────────────\n")
				termsafe.Printf("      Total TCO:  $%.2f/year\n", scenario.AnnualCost)

				// Add visual indicator for recommended vs not recommended scenarios
				if strings.Contains(scenario.Name, "⚠️") {
					termsafe.Printf("\n      ⚠️  This retrieval pattern is NOT RECOMMENDED for archive tiers.\n")
					termsafe.Printf("          Consider STANDARD or INTELLIGENT_TIERING for frequent access.\n")
				}
				termsafe.Println()
			}

			termsafe.Println("💡 TCO Analysis:")
			termsafe.Println("   • Archive tiers (Glacier, Deep Archive) are cost-effective for infrequent access")
			termsafe.Println("   • Retrieval costs can exceed storage savings if accessed frequently")
			termsafe.Println("   • Use INTELLIGENT_TIERING if access pattern is unpredictable")
			termsafe.Println("   • Early deletion penalties apply (30-180 days minimum storage)")
		}

		termsafe.Println("═══════════════════════════════════════════════════════════")
	}

	return nil
}

// firstYear is what e costs in its first year: 12 months, and its upload's
// requests once (#2522).
func firstYear(e *costs.CostEstimate) float64 {
	return 12*e.TotalMonthlyCost + e.TotalUploadCost
}

// afterFirstYear is what each year after the first saves, for the Annual
// Savings line, which gives it no note: costs.Saving's figure, but an
// increase under half a cent, which reads "$0.00" as nothing does, is "an
// increase of under $0.01", as CostChange words one (#2544's review, L2).
// Under a bound the least is rounded down, so an increase shows as one.
func afterFirstYear(saved float64, bounded bool) string {
	if !bounded && costs.Saves(-saved) && costs.Dollars(saved) == "$0.00" {
		return "an increase of under $0.01"
	}
	return costs.Saving(saved, bounded)
}

// requestsSaved is the PUT line's count of the requests saved, which can
// run against the cost: in DEEP_ARCHIVE a chunk's multipart create and
// parts are priced at a tenth of a PUT, so chunks can need more requests
// and still cost less. The line said "-125 requests reduced" (#2544's
// review, P1). cheaper says the line is a saving.
func requestsSaved(saved int, cheaper bool) string {
	n := humanize.Comma(int64(max(saved, -saved)))
	switch {
	case saved > 0 && cheaper:
		return n + " requests reduced"
	case saved > 0:
		return n + " fewer requests, at a higher price"
	case saved < 0 && cheaper:
		return n + " more requests, at a lower price"
	case saved < 0:
		return n + " more requests"
	}
	return "as many requests"
}

// changeNoteOf is CostChange's note on a saving of saved from cost, after a
// space, or "" when it has none.
func changeNoteOf(cost, saved float64, bounded bool) string {
	if note, _ := costs.CostChange(cost, cost-saved, bounded); note != "" {
		return " " + note
	}
	return ""
}

func init() {
	// Add estimate command to root (we'll need to add this to root.go)
}
