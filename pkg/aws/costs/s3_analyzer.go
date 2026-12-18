// Package costs provides S3 bucket cost analysis for existing storage
package costs

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// S3Analyzer analyzes existing S3 buckets and calculates cost savings from CargoShip chunking
type S3Analyzer struct {
	calculator *Calculator
	scanner    *s3.BucketScanner
	region     string
	provider   StorageProvider // Issue #170 Phase 3: Storage provider
}

// NewS3Analyzer creates a new S3 analyzer (AWS S3). Every AWS price comes from
// calculator (#1397): live when it has a pricing service, else the canonical
// table, and net of its contract pricing.
func NewS3Analyzer(calculator *Calculator, scanner *s3.BucketScanner, region string) *S3Analyzer {
	return &S3Analyzer{
		calculator: calculator,
		scanner:    scanner,
		region:     region,
		provider:   ProviderAWS,
	}
}

// NewS3AnalyzerWithProvider creates a new S3 analyzer with specified provider.
// A provider other than AWS is priced from its flat rates (GetProviderPricing),
// never from calculator's prices or contract.
// Issue #170 Phase 3: Support for S3-compatible providers
func NewS3AnalyzerWithProvider(calculator *Calculator, scanner *s3.BucketScanner, region string, provider StorageProvider) *S3Analyzer {
	return &S3Analyzer{
		calculator: calculator,
		scanner:    scanner,
		region:     region,
		provider:   provider,
	}
}

// S3AnalysisResult contains the analysis results for an existing S3 bucket.
//
// For AWS, every cost is priced as estimate prices it (#1397): live from the
// AWS Price List first, the canonical table second (pkg/aws/pricingfallback,
// with a warning), and net of the config file's contract pricing
// (cost_control.pricing). Each cost figure keeps its name and holds the net
// cost; the _list_net object beside it gives it at list prices and net, and the
// savings (#1391). A provider other than AWS is priced from CargoShip's flat
// rates for it (ProviderRates), and the contract never applies to it.
type S3AnalysisResult struct {
	// Bucket information
	BucketName string          `json:"bucket_name"`
	Prefix     string          `json:"prefix"`
	Region     string          `json:"region"`
	Provider   StorageProvider `json:"provider"` // Issue #170 Phase 3: Storage provider
	ScanTime   time.Time       `json:"scan_time"`
	IsSampled  bool            `json:"is_sampled"`

	// Current bucket statistics
	BucketStats *s3.BucketStats `json:"bucket_stats"`

	// Current cost breakdown
	CurrentCosts *CurrentCostBreakdown `json:"current_costs"`

	// Projected costs with CargoShip
	ProjectedCosts *ProjectedCostBreakdown `json:"projected_costs"`

	// Savings analysis
	Savings *SavingsAnalysis `json:"savings"`

	// Migration cost estimate
	MigrationCost *MigrationCostEstimate `json:"migration_cost"`

	// Recommendations
	Recommendations []string `json:"recommendations"`

	// DiscountsApplied names the discounts and price overrides that changed an
	// AWS price, in the order first applied.
	DiscountsApplied []string `json:"discounts_applied,omitempty"`
	// PriceSources says where each AWS price came from (#1312, #1391):
	// component, then price, then aws_pricing_api, fallback_pricing or
	// custom_pricing (a price override).
	PriceSources pricingfallback.Sources `json:"price_sources,omitempty"`
	// FallbackVerifiedOn is the fallback table's verified_on date when any
	// price came from it.
	FallbackVerifiedOn string `json:"fallback_table_verified_on,omitempty"`
	// ProviderRates says how a provider other than AWS is priced.
	ProviderRates string `json:"provider_rates,omitempty"`
}

// CurrentCostBreakdown shows costs for existing S3 storage. Each cost is net of
// the contract pricing; its _list_net gives it at list and net.
type CurrentCostBreakdown struct {
	// Monthly storage costs by tier
	StorageCost        float64        `json:"storage_cost"`
	StorageCostListNet pricing.Amount `json:"storage_cost_list_net"`

	// INTELLIGENT_TIERING monitoring fees
	MonitoringFees        float64        `json:"monitoring_fees"`
	MonitoringFeesListNet pricing.Amount `json:"monitoring_fees_list_net"`

	// Estimated monthly request costs
	RequestCosts        float64        `json:"request_costs"`
	RequestCostsListNet pricing.Amount `json:"request_costs_list_net"`

	// Total monthly cost
	TotalMonthlyCost        float64        `json:"total_monthly_cost"`
	TotalMonthlyCostListNet pricing.Amount `json:"total_monthly_cost_list_net"`

	// Annual projected cost
	TotalAnnualCost        float64        `json:"total_annual_cost"`
	TotalAnnualCostListNet pricing.Amount `json:"total_annual_cost_list_net"`

	// Breakdown by storage class
	ByStorageClass        map[string]float64        `json:"by_storage_class"`
	ByStorageClassListNet map[string]pricing.Amount `json:"by_storage_class_list_net"`

	// PerObjectAtLeast says the bucket's stats didn't count which objects
	// are under 128 KB in a class S3 bills them apart in: STANDARD_IA,
	// ONEZONE_IA and GLACIER_IR at 128 KB each, INTELLIGENT_TIERING with no
	// monitoring fee (#2469). Their objects are billed then the least S3
	// can bill them, so the savings are never more than S3 would give. A
	// scan counts them.
	PerObjectAtLeast bool `json:"per_object_at_least,omitempty"`
}

// ProjectedCostBreakdown shows costs after migrating to CargoShip. Each cost
// is net of the contract pricing; its _list_net gives it at list and net.
type ProjectedCostBreakdown struct {
	// Estimated chunk count
	EstimatedChunks int `json:"estimated_chunks"`

	// Monthly storage costs (same as before)
	StorageCost        float64        `json:"storage_cost"`
	StorageCostListNet pricing.Amount `json:"storage_cost_list_net"`

	// INTELLIGENT_TIERING monitoring fees (reduced)
	MonitoringFees        float64        `json:"monitoring_fees"`
	MonitoringFeesListNet pricing.Amount `json:"monitoring_fees_list_net"`

	// Request costs (amortized, effectively zero)
	RequestCosts        float64        `json:"request_costs"`
	RequestCostsListNet pricing.Amount `json:"request_costs_list_net"`

	// PerObjectAtMost says the chunks are in a class S3 bills an object
	// under 128 KB apart in: STANDARD_IA, ONEZONE_IA and GLACIER_IR at
	// 128 KB, INTELLIGENT_TIERING with no monitoring fee (#2469). The
	// chunks are modelled, so their sizes aren't known: they are billed the
	// most S3 can bill them, so the savings are never more than S3 would
	// give.
	PerObjectAtMost bool `json:"per_object_at_most,omitempty"`

	// Total monthly cost
	TotalMonthlyCost        float64        `json:"total_monthly_cost"`
	TotalMonthlyCostListNet pricing.Amount `json:"total_monthly_cost_list_net"`

	// Annual projected cost
	TotalAnnualCost        float64        `json:"total_annual_cost"`
	TotalAnnualCostListNet pricing.Amount `json:"total_annual_cost_list_net"`
}

// SavingsAnalysis shows savings from migrating to CargoShip, net of the
// contract pricing: the current net cost less the projected one.
type SavingsAnalysis struct {
	// Monthly savings; its _list_net is the saving at list prices and net.
	MonthlySavings        float64        `json:"monthly_savings"`
	MonthlySavingsListNet pricing.Amount `json:"monthly_savings_list_net"`

	// Annual savings
	AnnualSavings        float64        `json:"annual_savings"`
	AnnualSavingsListNet pricing.Amount `json:"annual_savings_list_net"`

	// Savings percentage
	SavingsPercentage float64 `json:"savings_percentage"`

	// Savings breakdown
	MinimumSizeSavings   float64 `json:"minimum_size_savings"`
	MonitoringFeeSavings float64 `json:"monitoring_fee_savings"`
	RequestCostSavings   float64 `json:"request_cost_savings"`

	// Payback period in days
	PaybackPeriodDays float64 `json:"payback_period_days"`
}

// MigrationCostEstimate estimates one-time cost to migrate to CargoShip
// format. Each cost is net of the contract pricing; its _list_net gives it at
// list and net.
type MigrationCostEstimate struct {
	// GET requests to read source objects
	GetRequestCost        float64        `json:"get_request_cost"`
	GetRequestCostListNet pricing.Amount `json:"get_request_cost_list_net"`

	// PUT requests to write chunks
	PutRequestCost        float64        `json:"put_request_cost"`
	PutRequestCostListNet pricing.Amount `json:"put_request_cost_list_net"`

	// Data transfer costs (if cross-region)
	TransferCost float64 `json:"transfer_cost"`

	// Total one-time migration cost
	TotalCost        float64        `json:"total_cost"`
	TotalCostListNet pricing.Amount `json:"total_cost_list_net"`
}

// Analyze performs cost analysis on an existing S3 bucket
func (a *S3Analyzer) Analyze(ctx context.Context) (*S3AnalysisResult, error) {
	// Scan the bucket
	stats, err := a.scanner.Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to scan bucket: %w", err)
	}
	return a.analyzeStats(ctx, stats)
}

// analyzeStats is Analyze for a bucket already scanned.
func (a *S3Analyzer) analyzeStats(ctx context.Context, stats *s3.BucketStats) (*S3AnalysisResult, error) {
	// Calculate current costs
	currentCosts, err := a.calculateCurrentCosts(ctx, stats)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate current costs: %w", err)
	}

	// Calculate projected costs with CargoShip chunking
	projectedCosts, err := a.calculateProjectedCosts(ctx, stats)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate projected costs: %w", err)
	}

	// Calculate savings
	savings := a.calculateSavings(currentCosts, projectedCosts)

	// Estimate migration cost
	migrationCost := a.estimateMigrationCost(ctx, stats, projectedCosts.EstimatedChunks)

	// Calculate payback period
	if savings.MonthlySavings > 0 {
		savings.PaybackPeriodDays = (migrationCost.TotalCost / savings.MonthlySavings) * 30
	}

	// Generate recommendations
	recommendations := a.generateRecommendations(stats, savings, migrationCost, currentCosts.TotalMonthlyCost,
		currentCosts.PerObjectAtLeast || projectedCosts.PerObjectAtMost)

	result := &S3AnalysisResult{
		Region:          a.region,
		Provider:        a.provider, // Issue #170 Phase 3
		ScanTime:        time.Now(),
		IsSampled:       stats.IsSampled,
		BucketStats:     stats,
		CurrentCosts:    currentCosts,
		ProjectedCosts:  projectedCosts,
		Savings:         savings,
		MigrationCost:   migrationCost,
		Recommendations: recommendations,
	}
	if p := a.providerPricing(); p != nil {
		result.ProviderRates = p.Describe()
		return result, nil
	}
	result.DiscountsApplied = a.calculator.DiscountsApplied()
	result.PriceSources = a.calculator.PriceSources()
	if result.PriceSources.AnyTable() {
		result.FallbackVerifiedOn = pricingfallback.VerifiedOn
	}
	return result, nil
}

// providerPricing is the flat rates a's provider is priced from, or nil for
// AWS, which a's calculator prices (#1397).
func (a *S3Analyzer) providerPricing() *ProviderPricing {
	return GetProviderPricing(a.provider, a.region)
}

// unpriced is a cost the contract pricing doesn't apply to: an S3-compatible
// provider's flat-rate cost, its list and net the same.
func unpriced(cost float64) pricing.Amount { return pricing.NewAmount(cost, cost) }

// bytesPerGB is the bytes in a GB as S3 bills it (a GiB).
const bytesPerGB = 1024 * 1024 * 1024

// storageClassesOf returns the storage classes stats holds objects in, in a
// fixed order, so the prices are looked up, warned about and summed the same
// way on every run.
func storageClassesOf(stats *s3.BucketStats) []types.ObjectStorageClass {
	seen := map[types.ObjectStorageClass]bool{}
	for c := range stats.StorageClassCounts {
		seen[c] = true
	}
	for c := range stats.StorageClassSizes {
		seen[c] = true
	}
	classes := make([]types.ObjectStorageClass, 0, len(seen))
	for c := range seen {
		classes = append(classes, c)
	}
	slices.Sort(classes)
	return classes
}

// byteShare is the share of stats's bytes in storageClass, or of its objects
// when it holds no bytes; 0 for an empty bucket.
func byteShare(stats *s3.BucketStats, storageClass types.ObjectStorageClass) float64 {
	switch {
	case stats.TotalSize > 0:
		return float64(stats.StorageClassSizes[storageClass]) / float64(stats.TotalSize)
	case stats.ObjectCount > 0:
		return float64(stats.StorageClassCounts[storageClass]) / float64(stats.ObjectCount)
	default:
		return 0
	}
}

// A month's requests, as analyze models them: 10% of the objects read once
// (GET), and LIST calls numbering 1% of the objects.
const (
	monthlyGetShare  = 0.1
	monthlyListShare = 0.01
)

// calculateCurrentCosts calculates current monthly costs for existing S3 storage
func (a *S3Analyzer) calculateCurrentCosts(ctx context.Context, stats *s3.BucketStats) (*CurrentCostBreakdown, error) {
	byClass := map[string]pricing.Amount{}
	var storage, monitoring, requests pricing.Amount
	var atLeast bool // #2469

	// Issue #170 Phase 3: an S3-compatible provider's flat rates; nil for AWS.
	providerPricing := a.providerPricing()

	// Calculate storage costs by tier
	for _, storageClass := range storageClassesOf(stats) {
		sizeGB := float64(stats.StorageClassSizes[storageClass]) / bytesPerGB
		objectCount := stats.StorageClassCounts[storageClass]

		// Convert to CargoShip config storage class
		configClass := s3.ConvertToStorageClass(storageClass)
		avgFileSizeKB := (sizeGB * 1024 * 1024) / float64(objectCount)

		var storageCost pricing.Amount
		if providerPricing == nil {
			// AWS, through the calculator (#1397): the class's price, live
			// first, net of the contract, with each object billed at least the
			// class's minimum size, and GLACIER's and DEEP_ARCHIVE's 40 KB
			// overhead on every object (#1445); the INTELLIGENT_TIERING
			// monitoring fee for monitored objects (128 KB or more); a month's
			// GETs at the class's GET rate. #2469: the minimum and the fee by
			// each object's size, as the scan counts the small ones; they
			// were by the class's average size. Stats that don't count them
			// bill the least S3 can.
			bytes := stats.StorageClassSizes[storageClass]
			var billed pricingfallback.BilledStorage
			var monitored int64
			if small, ok := stats.SmallObjectsOf(storageClass); ok {
				billed, monitored = pricingfallback.BilledObjects(configClass, objectCount, bytes, &small, objectCount, bytes)
			} else {
				billed, monitored = pricingfallback.BilledObjectsAtLeast(configClass, objectCount, bytes)
				atLeast = atLeast || billedBySize(configClass)
			}
			storageCost = a.calculator.billedAmount(ctx, configClass, billed)
			monitoring = monitoring.Plus(a.calculator.MonitoringAmount(configClass, monitored))
			gets := int(float64(objectCount) * monthlyGetShare)
			requests = requests.Plus(a.calculator.getRequestRate(ctx, configClass).Cost(float64(gets) / 1000))
		} else {
			// S3-compatible provider: Use flat provider pricing
			// Apply minimum size penalty if provider has it
			cost := providerPricing.CalculateProviderStorageCost(sizeGB)
			if providerPricing.HasMinimumSizePenalty {
				chargedSizeGB := a.calculator.calculateChargedSize(int(objectCount), sizeGB, configClass, avgFileSizeKB)
				cost = providerPricing.CalculateProviderStorageCost(chargedSizeGB)
			}
			storageCost = unpriced(cost)
			if providerPricing.HasMonitoringFees && storageClass == types.ObjectStorageClassIntelligentTiering {
				monitoring = monitoring.Plus(unpriced(providerPricing.CalculateProviderMonitoringCost(objectCount)))
			}
		}

		byClass[string(storageClass)] = storageCost
		storage = storage.Plus(storageCost)
	}

	// Estimate monthly request costs (assume moderate access pattern)
	listRequests := int(float64(stats.ObjectCount) * monthlyListShare)
	if providerPricing == nil {
		// A LIST is billed at STANDARD's rate, whatever the objects' class.
		requests = requests.Plus(a.calculator.listRequestRate(ctx).Cost(float64(listRequests) / 1000))
	} else {
		getRequests := int(float64(stats.ObjectCount) * monthlyGetShare)
		requests = unpriced(providerPricing.CalculateProviderRequestCost(getRequests, 0, listRequests))
	}

	total := storage.Plus(monitoring).Plus(requests)
	breakdown := &CurrentCostBreakdown{
		StorageCost: storage.NetCost, StorageCostListNet: storage,
		MonitoringFees: monitoring.NetCost, MonitoringFeesListNet: monitoring,
		RequestCosts: requests.NetCost, RequestCostsListNet: requests,
		TotalMonthlyCost: total.NetCost, TotalMonthlyCostListNet: total,
		TotalAnnualCost: total.Times(12).NetCost, TotalAnnualCostListNet: total.Times(12),
		ByStorageClass:        make(map[string]float64, len(byClass)),
		ByStorageClassListNet: byClass,
		PerObjectAtLeast:      atLeast,
	}
	for class, cost := range byClass {
		breakdown.ByStorageClass[class] = cost.NetCost
	}
	return breakdown, nil
}

// billedBySize is whether S3 bills an object of storageClass under 128 KB
// apart from its size: STANDARD_IA, ONEZONE_IA and GLACIER_IR at 128 KB, and
// INTELLIGENT_TIERING with no monitoring fee (#2469).
func billedBySize(storageClass config.StorageClass) bool {
	return pricingfallback.MinBillableObjectBytes(storageClass) == pricingfallback.SmallObjectBytes ||
		storageClass == config.StorageClassIntelligentTiering
}

// calculateProjectedCosts calculates projected costs after migrating to CargoShip
func (a *S3Analyzer) calculateProjectedCosts(ctx context.Context, stats *s3.BucketStats) (*ProjectedCostBreakdown, error) {
	breakdown := &ProjectedCostBreakdown{}

	// Estimate chunk count (assume 100 files per chunk or 10MB per chunk, whichever gives larger chunks)
	filesPerChunk := 100
	chunkCount := int(stats.ObjectCount) / filesPerChunk
	if chunkCount < 1 {
		chunkCount = 1
	}

	// Alternative: size-based chunking (10MB per chunk)
	totalSizeGB := float64(stats.TotalSize) / bytesPerGB
	sizeBasedChunkCount := int(totalSizeGB * 1024 / 10) // 10MB per chunk
	if sizeBasedChunkCount > chunkCount {
		chunkCount = sizeBasedChunkCount
	}

	// Cap at reasonable maximum (1M chunks)
	if chunkCount > 1000000 {
		chunkCount = 1000000
	}

	breakdown.EstimatedChunks = chunkCount

	// Issue #170 Phase 3: an S3-compatible provider's flat rates; nil for AWS.
	providerPricing := a.providerPricing()

	// Calculate storage costs by tier (no minimum size penalty for large chunks)
	var storage, monitoring pricing.Amount
	for _, storageClass := range storageClassesOf(stats) {
		sizeGB := float64(stats.StorageClassSizes[storageClass]) / bytesPerGB

		// Convert to CargoShip config storage class
		configClass := s3.ConvertToStorageClass(storageClass)

		// The chunks holding this tier's share of the bytes.
		tierChunks := int(float64(chunkCount) * byteShare(stats, storageClass))
		if tierChunks < 1 {
			tierChunks = 1
		}

		if providerPricing == nil {
			// AWS, through the calculator: GLACIER's and DEEP_ARCHIVE's
			// overhead on every chunk (#1445), and the monitoring fee per
			// chunk rather than per object (#1397). #2469: the chunks are
			// modelled, so their sizes aren't known: the 128 KB minimum and
			// the fee are the most S3 can bill them. They were by the
			// chunks' average size, all of them or none.
			bytes := stats.StorageClassSizes[storageClass]
			billed, monitored := pricingfallback.BilledObjectsAtMost(configClass, int64(tierChunks), bytes)
			storage = storage.Plus(a.calculator.billedAmount(ctx, configClass, billed))
			monitoring = monitoring.Plus(a.calculator.MonitoringAmount(configClass, monitored))
			breakdown.PerObjectAtMost = breakdown.PerObjectAtMost || billedBySize(configClass)
			continue
		}
		// S3-compatible provider: Use flat provider pricing (no minimum size penalty)
		storage = storage.Plus(unpriced(providerPricing.CalculateProviderStorageCost(sizeGB)))
		if providerPricing.HasMonitoringFees && storageClass == types.ObjectStorageClassIntelligentTiering {
			monitoring = monitoring.Plus(unpriced(providerPricing.CalculateProviderMonitoringCost(int64(tierChunks))))
		}
	}

	// Request costs are effectively zero after chunking (amortized over time)
	var requests pricing.Amount

	total := storage.Plus(monitoring).Plus(requests)
	breakdown.StorageCost, breakdown.StorageCostListNet = storage.NetCost, storage
	breakdown.MonitoringFees, breakdown.MonitoringFeesListNet = monitoring.NetCost, monitoring
	breakdown.RequestCosts, breakdown.RequestCostsListNet = requests.NetCost, requests
	breakdown.TotalMonthlyCost, breakdown.TotalMonthlyCostListNet = total.NetCost, total
	breakdown.TotalAnnualCost, breakdown.TotalAnnualCostListNet = total.Times(12).NetCost, total.Times(12)
	return breakdown, nil
}

// calculateSavings calculates savings from migrating to CargoShip
func (a *S3Analyzer) calculateSavings(current *CurrentCostBreakdown, projected *ProjectedCostBreakdown) *SavingsAnalysis {
	savings := &SavingsAnalysis{}

	// Calculate total savings, net and at list prices
	monthly := pricing.NewAmount(current.TotalMonthlyCostListNet.ListCost-projected.TotalMonthlyCostListNet.ListCost,
		current.TotalMonthlyCost-projected.TotalMonthlyCost)
	savings.MonthlySavings, savings.MonthlySavingsListNet = monthly.NetCost, monthly
	savings.AnnualSavings, savings.AnnualSavingsListNet = monthly.Times(12).NetCost, monthly.Times(12)

	// Calculate percentage
	if current.TotalMonthlyCost > 0 {
		savings.SavingsPercentage = (savings.MonthlySavings / current.TotalMonthlyCost) * 100
	}

	// Breakdown savings
	savings.MinimumSizeSavings = (current.StorageCost - projected.StorageCost)
	savings.MonitoringFeeSavings = current.MonitoringFees - projected.MonitoringFees
	savings.RequestCostSavings = current.RequestCosts - projected.RequestCosts

	return savings
}

// estimateMigrationCost estimates one-time cost to migrate to CargoShip format
func (a *S3Analyzer) estimateMigrationCost(ctx context.Context, stats *s3.BucketStats, chunkCount int) *MigrationCostEstimate {
	estimate := &MigrationCostEstimate{}

	var get, put pricing.Amount
	if providerPricing := a.providerPricing(); providerPricing != nil {
		// Issue #170 Phase 3: an S3-compatible provider's flat rates.
		get = unpriced(providerPricing.CalculateProviderRequestCost(int(stats.ObjectCount), 0, 0))
		put = unpriced(providerPricing.CalculateProviderRequestCost(0, chunkCount, 0))
	} else {
		// AWS, through the calculator (#1397): a GET of each object at its
		// class's GET rate, and a PUT of each chunk at its class's PUT rate,
		// the chunks split between the classes by their bytes.
		for _, storageClass := range storageClassesOf(stats) {
			configClass := s3.ConvertToStorageClass(storageClass)
			objects := float64(stats.StorageClassCounts[storageClass])
			get = get.Plus(a.calculator.getRequestRate(ctx, configClass).Cost(objects / 1000))
			chunks := float64(chunkCount) * byteShare(stats, storageClass)
			put = put.Plus(a.calculator.PutRequestRate(ctx, configClass).Cost(chunks / 1000))
		}
	}
	estimate.GetRequestCost, estimate.GetRequestCostListNet = get.NetCost, get
	estimate.PutRequestCost, estimate.PutRequestCostListNet = put.NetCost, put

	// Data transfer is FREE within the same region (no cross-region by default)
	estimate.TransferCost = 0.0

	// Total migration cost
	total := get.Plus(put)
	estimate.TotalCost, estimate.TotalCostListNet = total.NetCost, total

	return estimate
}

// paybackHorizonMonths is the longest payback, in 30-day months, that
// analyze's recommendations advise migrating for (#2506). A saving that
// takes longer to pay the migration back, or is under a cent a month, is
// negligible.
const paybackHorizonMonths = 12

// paybackText is a payback of days in hours, days, months or years, each
// rounded by round (#2502: up, for the longest a bound's payback can be).
func paybackText(days float64, round func(x, scale float64) float64) string {
	switch {
	case days < 1:
		return fmt.Sprintf("%.1f hours", round(days*24, 10))
	case days < 30:
		return fmt.Sprintf("%.0f days", round(days, 1))
	case days < 24*30:
		return fmt.Sprintf("%.1f months", round(days/30, 10))
	}
	return fmt.Sprintf("%.0f years", round(days/365, 1))
}

// generateRecommendations generates actionable recommendations based on
// analysis. current is the bucket's monthly cost now, which the savings are
// of; bounded says the savings are the least they can be, a side being a
// bound (#2469).
func (a *S3Analyzer) generateRecommendations(stats *s3.BucketStats, savings *SavingsAnalysis, migration *MigrationCostEstimate,
	current float64, bounded bool) []string {
	var recommendations []string
	// #2488: the least savings and reduction, and the longest payback.
	// #2502's review: rounded down and up, as a bound to the nearest could
	// be over the least or under the most it bounds.
	atLeast, atMost := "", ""
	least, most := func(x, _ float64) float64 { return x }, func(x, _ float64) float64 { return x }
	if bounded {
		atLeast, atMost = "at least ", "at most "
		least, most = RoundDown, RoundUp
	}

	// Issue #170 Phase 3: Add provider-specific benefit message
	providerPricing := a.providerPricing()
	if providerPricing != nil {
		recommendations = append(recommendations, fmt.Sprintf("🌐 %s: %s",
			providerPricing.Name, providerPricing.GetProviderBenefitMessage()))
	}

	// #2506: a negligible saving, under a cent a month or paying the
	// migration back over paybackHorizonMonths, isn't advice to migrate. It
	// got all of it: a STANDARD bucket of large objects saving a fraction of
	// a cent, paid back in centuries, was told "MIGRATION: Dataset size
	// supports quick migration". Under a bound the saving is the least it can
	// be, and the payback the longest (#2469).
	//
	// #2519's review: the gate tests the figures analyze's table shows, the
	// saving to the cent and the payback to a tenth of a month, rounded as
	// the table rounds them. On the raw figures, a saving of $0.005 up to
	// $0.01 showed "Monthly Savings: $0.01" beside "under $0.01/month", and
	// a payback of 361 days "12.0 months, over the 12-month horizon".
	underACent := fmt.Sprintf("%.2f", least(savings.MonthlySavings, 100)) == "0.00"
	months, _ := strconv.ParseFloat(fmt.Sprintf("%.1f", most(savings.PaybackPeriodDays/30, 10)), 64)
	if savings.MonthlySavings > 0 && (underACent || months > paybackHorizonMonths) {
		payback := paybackText(savings.PaybackPeriodDays, most)
		switch {
		case underACent && bounded:
			return append(recommendations, fmt.Sprintf(
				"ℹ️  NEGLIGIBLE SAVING SHOWN: the least it can save is under $0.01/month, paying back the $%.2f migration in at most %s, so migrating isn't recommended on these figures",
				migration.TotalCost, payback))
		case underACent:
			return append(recommendations, fmt.Sprintf(
				"ℹ️  NEGLIGIBLE SAVING: under $0.01/month, paying back the $%.2f migration in %s, so migrating isn't recommended on cost",
				migration.TotalCost, payback))
		case bounded:
			return append(recommendations, fmt.Sprintf(
				"ℹ️  NEGLIGIBLE SAVING SHOWN: at least $%.2f/month pays back the $%.2f migration in at most %s, over the %d-month horizon, so migrating isn't recommended on these figures",
				least(savings.MonthlySavings, 100), migration.TotalCost, payback, paybackHorizonMonths))
		}
		return append(recommendations, fmt.Sprintf(
			"ℹ️  NEGLIGIBLE SAVING: $%.2f/month pays back the $%.2f migration in %s, over the %d-month horizon, so migrating isn't recommended on cost",
			savings.MonthlySavings, migration.TotalCost, payback, paybackHorizonMonths))
	}

	// Recommendation based on savings. #2502's round-2 review: the
	// reduction is analyze's Monthly Savings note, from the one formula
	// (CostChange). SavingsPercentage is the same figure worked another
	// way, which can print a tenth apart at a .x5.
	saved := least(savings.MonthlySavings, 100)
	reduction, _ := CostChange(current, current-savings.MonthlySavings, bounded)
	// #2556's review: over a share by more than its last bits (over); a
	// share of exactly 90% was 90.000000000000014%.
	if over(savings.SavingsPercentage, 90) {
		recommendations = append(recommendations, fmt.Sprintf(
			"⚡ CRITICAL: Migrate now. Savings: %s$%.2f/month %s", atLeast, saved, reduction))
	} else if over(savings.SavingsPercentage, 50) {
		recommendations = append(recommendations, fmt.Sprintf(
			"💰 HIGH: Significant savings available: %s$%.2f/month %s", atLeast, saved, reduction))
	} else if over(savings.SavingsPercentage, 20) {
		recommendations = append(recommendations, fmt.Sprintf(
			"✅ MEDIUM: Moderate savings available: %s$%.2f/month %s", atLeast, saved, reduction))
	}

	// #2488: what follows is advice to migrate, for the savings it gives. A
	// migration that saves nothing a month has no payback, which is left at
	// 0, so it was "IMMEDIATE ROI: Payback in 0.0 hours"; any figure is
	// over a share of savings under 0, so each source was named their
	// primary one; and the bucket was a "PERFECT FIT" for "massive
	// monitoring fee savings".
	// #2502's review: CargoShip has no rates for a custom provider, so its
	// costs are $0 for want of them, and what migrating saves isn't known.
	// Another provider's say only what it costs: its benefit line, above,
	// gives other reasons.
	switch {
	case savings.MonthlySavings > 0:
	case providerPricing != nil && providerPricing.Provider == ProviderCustom:
		return append(recommendations,
			"ℹ️  SAVINGS NOT KNOWN: CargoShip has no rates for this provider, so it can't say what migrating would save")
	case providerPricing != nil:
		return append(recommendations,
			"ℹ️  NO COST SAVING: at this provider's rates CargoShip's projection costs no less a month than the bucket does now, so cost alone doesn't call for migrating")
	case bounded:
		return append(recommendations,
			"ℹ️  NO SAVINGS SHOWN: the least CargoShip's projection can save a month isn't positive, so migrating isn't recommended on these figures")
	default:
		return append(recommendations,
			"ℹ️  NO SAVINGS: CargoShip's projection costs no less a month than the bucket does now, so migrating isn't recommended")
	}

	// Payback period recommendation
	if savings.PaybackPeriodDays < 1 {
		recommendations = append(recommendations, fmt.Sprintf(
			"⏱️  IMMEDIATE ROI: Payback in %s%.1f hours (migration cost: $%.2f)",
			atMost, most(savings.PaybackPeriodDays*24, 10), migration.TotalCost))
	} else if savings.PaybackPeriodDays < 30 {
		recommendations = append(recommendations, fmt.Sprintf(
			"⏱️  FAST ROI: Payback in %s%.0f days (migration cost: $%.2f)",
			atMost, most(savings.PaybackPeriodDays, 1), migration.TotalCost))
	}

	// Primary savings source. #2488: the fees' saving, not a percentage:
	// "(99.9% reduction)" was written in, whatever the fees were. #2506:
	// when the rest costs more after migrating, the fees save more than the
	// total, which isn't a share of it. Each part's saving is the least it
	// can be under a bound, so what the rest costs more is the most.
	// #2537: a saving under half a cent is "under $0.01" (Saving): the
	// fees' share of a total shown as $0.01 read "at least $0.00/month of
	// the savings".
	switch rest := savings.MonitoringFeeSavings - savings.MonthlySavings; {
	case rest > lastBits(savings.MonthlySavings, 1e-6):
		recommendations = append(recommendations, fmt.Sprintf(
			"📊 PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees save %s/month; the rest costs %s$%.2f/month more",
			Saving(savings.MonitoringFeeSavings, bounded), atMost, most(rest, 100)))
	case savings.MonitoringFeeSavings > savings.MonthlySavings*0.8:
		recommendations = append(recommendations, fmt.Sprintf(
			"📊 PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees, %s/month of the savings",
			Saving(savings.MonitoringFeeSavings, bounded)))
	}

	// #2537: "(small files costing 2-4x more)" was written in, whatever
	// the bucket's objects cost. The line gives the saving, the table's
	// Minimum size penalty, as the fees' line does.
	switch rest := savings.MinimumSizeSavings - savings.MonthlySavings; {
	case rest > lastBits(savings.MonthlySavings, 1e-6):
		recommendations = append(recommendations, fmt.Sprintf(
			"📦 PRIMARY SAVINGS: the minimum size penalty saves %s/month; the rest costs %s$%.2f/month more",
			Saving(savings.MinimumSizeSavings, bounded), atMost, most(rest, 100)))
	case savings.MinimumSizeSavings > savings.MonthlySavings*0.5:
		recommendations = append(recommendations, fmt.Sprintf(
			"📦 PRIMARY SAVINGS: the minimum size penalty, %s/month of the savings",
			Saving(savings.MinimumSizeSavings, bounded)))
	}

	// File distribution recommendations (Issue #170 Phase 2: More detailed workload analysis)
	avgFileSize := stats.AverageSize / (1024 * 1024) // MB
	smallFilePct := float64(stats.SmallFiles) / float64(stats.ObjectCount) * 100
	mediumFilePct := float64(stats.MediumFiles) / float64(stats.ObjectCount) * 100

	if avgFileSize < 1.0 {
		recommendations = append(recommendations,
			fmt.Sprintf("🔍 IDEAL CANDIDATE: Small average file size (%.1f KB) benefits most from chunking", avgFileSize*1024))
	}

	// Workload-specific recommendations based on file size distribution
	if smallFilePct > 80 {
		// #2537: the minimum size penalty only when chunking saves some.
		// It was said of STANDARD, which bills no minimum size.
		gain := "chunking reduces the object count"
		if Saves(savings.MinimumSizeSavings) {
			gain = "chunking saves " + Saving(savings.MinimumSizeSavings, bounded) + "/month of minimum size penalty"
		}
		recommendations = append(recommendations,
			fmt.Sprintf("📦 SMALL FILES WORKLOAD: %.0f%% of files <1MB - %s", smallFilePct, gain))
	} else if mediumFilePct > 50 {
		recommendations = append(recommendations,
			fmt.Sprintf("📦 MEDIUM FILES WORKLOAD: %.0f%% of files 1-100MB - good chunking candidate", mediumFilePct))
	} else if large := stats.LargeFiles + stats.HugeFiles; 2*large > stats.ObjectCount {
		// #2556: over half is a count, and the share one division. Two
		// percentages summed read over half of exactly half, by the
		// rounding arm64 or amd64 gave the sum: arm64 fuses one's
		// multiplication into it.
		largeFilePct := float64(100*large) / float64(stats.ObjectCount)
		// #2506: monitoring fees only when chunking saves some; STANDARD
		// and most classes charge none.
		gain := "the object count"
		if savings.MonitoringFeeSavings > 0 {
			gain = "monitoring fees"
		}
		recommendations = append(recommendations,
			fmt.Sprintf("📦 LARGE FILES WORKLOAD: %.0f%% of files >100MB - chunking still reduces %s", largeFilePct, gain))
	}

	// Object count recommendations. #2537: they promised "massive" or
	// "significant monitoring fee savings" of any bucket of over 100,000
	// objects, in STANDARD too, which charges no fee. They give the fees'
	// saving, and appear only when it shows as a cent or more.
	if fees := savings.MonitoringFeeSavings; fees > 0 && fmt.Sprintf("%.2f", least(fees, 100)) != "0.00" {
		saved := Saving(fees, bounded) + "/month of monitoring fees"
		if stats.ObjectCount > 1000000 {
			recommendations = append(recommendations,
				fmt.Sprintf("🎯 PERFECT FIT: Large object count (%s objects) - chunking saves %s",
					humanizeNumber(stats.ObjectCount), saved))
		} else if stats.ObjectCount > 100000 {
			recommendations = append(recommendations,
				fmt.Sprintf("🎯 GREAT FIT: %s objects - chunking saves %s",
					humanizeNumber(stats.ObjectCount), saved))
		}
	}

	// Migration strategy
	if stats.TotalSize > 1024*1024*1024*1024 { // > 1 TB
		recommendations = append(recommendations,
			"⚠️  MIGRATION: Large dataset - migrate incrementally or in parallel")
	} else {
		recommendations = append(recommendations,
			"✅ MIGRATION: Dataset size supports quick migration (< 1 day expected)")
	}

	// Zero-downtime migration
	recommendations = append(recommendations,
		"🔒 ZERO DOWNTIME: Create a new bucket, migrate in parallel, cut over when ready")

	return recommendations
}

// humanizeNumber formats a number with commas for readability
// Issue #170 Phase 2: Helper function for better number formatting
func humanizeNumber(n int64) string {
	if n >= 1000000 {
		return fmt.Sprintf("%.1fM", float64(n)/1000000)
	} else if n >= 1000 {
		return fmt.Sprintf("%.1fK", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}
