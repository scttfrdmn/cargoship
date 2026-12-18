// Package costs provides cost estimation and optimization for CargoShip AWS operations
//
// A gate on a computed float, a line printed or a figure kept for being over
// a threshold or not 0, compares counts (integer arithmetic) or allows a
// tolerance, never > 0 or == 0 on a difference of two costs. Go may fuse a
// multiplication into the addition or subtraction that follows it (an FMA on
// arm64, not on amd64), rounding once where the other architecture rounds
// twice: a cost less itself worked out another way is then the product's
// rounding, its last bits, not 0. Where two figures must agree to the bit,
// round each product with an explicit float64 conversion, as
// pricing.Rate.Cost does (#2556).
package costs

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// Calculator provides cost estimation for S3 operations
type Calculator struct {
	region         string
	pricingService *pricing.Service

	// offline is why a calculator without a pricing service has no live
	// prices.
	offline pricingfallback.Reason
	// notify, when set, is told of each price taken from the fallback table
	// (#1391): pricingfallback.Warn for a command's stderr.
	notify func(pricingfallback.Fallback)

	// contract is the user's contract pricing (cost_control.pricing, #1391):
	// every price c gives is net of it. nil is none.
	contract *pricing.Contract

	mu      sync.Mutex
	sources pricingfallback.Sources
	// applied names the discounts and price overrides that changed a price.
	applied []string
}

// WithContract makes c price net of contract, the user's contract pricing
// (cost_control.pricing, #1391), and returns c. EstimateArchives then gives
// each total at list prices too.
func (c *Calculator) WithContract(contract *pricing.Contract) *Calculator {
	c.contract = contract
	return c
}

// withoutContract is c pricing at list: the same prices and warnings, with no
// contract.
func (c *Calculator) withoutContract() *Calculator {
	return &Calculator{region: c.region, pricingService: c.pricingService, offline: c.offline, notify: c.notify,
		sources: pricingfallback.Sources{}}
}

// rate returns list's rate under c's contract for class's component price,
// recording what changed it; verb is as pricing.Contract.Rate takes it.
func (c *Calculator) rate(class config.StorageClass, component pricingfallback.Component, verb string, list float64) pricing.Rate {
	r := c.contract.Rate(class, component, verb, list)
	if r.Override || r.Net != r.List {
		c.mu.Lock()
		c.applied = pricing.MergeNames(c.applied, r.Applied...)
		c.mu.Unlock()
	}
	return r
}

// DiscountsApplied names the discounts and price overrides that changed a
// price c gave, in the order first applied.
func (c *Calculator) DiscountsApplied() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.applied)
}

// NewCalculator creates a cost calculator for the specified region that prices
// from the fallback table: for a command that doesn't read live prices.
func NewCalculator(region string) *Calculator {
	return &Calculator{region: region, offline: pricingfallback.ReasonNotLive, sources: pricingfallback.Sources{}}
}

// NewOfflineCalculator is NewCalculator for a run that asked not to read live
// prices (estimate --offline-pricing).
func NewOfflineCalculator(region string) *Calculator {
	c := NewCalculator(region)
	c.offline = pricingfallback.ReasonOffline
	return c
}

// NewCalculatorWithPricing creates a calculator with real-time pricing
func NewCalculatorWithPricing(region string, pricingService *pricing.Service) *Calculator {
	return &Calculator{region: region, pricingService: pricingService, sources: pricingfallback.Sources{}}
}

// WarnFallbacks makes c tell notify of each price it takes from the fallback
// table (pricingfallback.Warn prints it on stderr, once per run per class,
// component and reason), and returns c.
func (c *Calculator) WarnFallbacks(notify func(pricingfallback.Fallback)) *Calculator {
	c.notify = notify
	return c
}

// PriceSources returns where each price c has used came from (#1312, #1391).
func (c *Calculator) PriceSources() pricingfallback.Sources {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := pricingfallback.Sources{}
	out.Merge(c.sources)
	return out
}

// priceRate returns key's component price at list and net of c's contract
// (#1391): the list price live when c has one (live reports it), else the
// table's. It records where the price came from (the user's, for a price
// override) and, for the table's, tells notify why. key names the price in
// PriceSources; verb is as pricing.Contract.Rate takes it.
func (c *Calculator) priceRate(ctx context.Context, component pricingfallback.Component, class config.StorageClass, key, verb string,
	live func(*pricing.PriceData) (float64, bool), table float64) pricing.Rate {
	r := c.rate(class, component, verb, c.listPrice(ctx, component, class, key, live, table))
	if r.Override {
		c.record(component, key, pricingfallback.SourceCustom)
	}
	return r
}

// listPrice is priceRate's list price.
func (c *Calculator) listPrice(ctx context.Context, component pricingfallback.Component, class config.StorageClass, key string,
	live func(*pricing.PriceData) (float64, bool), table float64) float64 {
	reason := c.offline
	var err error
	if c.pricingService != nil {
		var data *pricing.PriceData
		if data, err = c.pricingService.GetPricing(ctx, c.region); err == nil {
			if p, ok := live(data); ok {
				c.record(component, key, pricingfallback.SourceLive)
				return p
			}
			reason = pricingfallback.ReasonNotListed
		} else {
			reason = pricing.FallbackReason(err)
		}
	}
	c.fellBack(pricingfallback.Fallback{Class: class, Component: component, Region: c.region, Reason: reason, Err: err}, key)
	return table
}

// fellBack records f's price, under key, as the table's, and tells notify.
func (c *Calculator) fellBack(f pricingfallback.Fallback, key string) {
	c.record(f.Component, key, pricingfallback.SourceTable)
	if c.notify != nil {
		c.notify(f)
	}
}

// record records where key's component price came from.
func (c *Calculator) record(component pricingfallback.Component, key, source string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sources.Set(component, key, source)
}

// CostEstimate represents a comprehensive cost breakdown
type CostEstimate struct {
	// Storage costs (monthly)
	StorageCosts CostBreakdown `json:"storage_costs"`

	// Data transfer costs (one-time)
	TransferCosts CostBreakdown `json:"transfer_costs"`

	// Request costs (one-time)
	RequestCosts CostBreakdown `json:"request_costs"`

	// Total costs, priced in each archive's own storage class (#995)
	TotalUploadCost  float64 `json:"total_upload_cost"`  // One-time upload cost
	TotalMonthlyCost float64 `json:"total_monthly_cost"` // Monthly storage cost
	TotalAnnualCost  float64 `json:"total_annual_cost"`  // Annual cost projection

	// UploadRequests is how many requests TotalUploadCost prices: every
	// archive's PutObject, or its multipart create, parts and complete (#1529).
	UploadRequests int64 `json:"upload_requests"`
	// UploadMode is how the archives are sent (#1529): UploadModeChunked
	// (EstimateArchives) or UploadModeDirect (EstimateDirectFiles); "" for a
	// comparison's sides.
	UploadMode string `json:"upload_mode,omitempty"`

	// StorageClass is the class the totals are priced in, or "" when the
	// archives use more than one.
	StorageClass config.StorageClass `json:"storage_class,omitempty"`

	// Optimization recommendations
	Recommendations []Recommendation `json:"recommendations"`

	// Metadata
	Region       string    `json:"region"`
	CalculatedAt time.Time `json:"calculated_at"`
	TotalSizeGB  float64   `json:"total_size_gb"`
	ArchiveCount int       `json:"archive_count"`

	// PriceSources says where each price the estimate used came from (#1312,
	// #1391): component, then price, then aws_pricing_api, fallback_pricing
	// or custom_pricing (a price override).
	PriceSources pricingfallback.Sources `json:"price_sources,omitempty"`
	// FallbackVerifiedOn is the fallback table's verified_on date when any
	// price came from it.
	FallbackVerifiedOn string `json:"fallback_table_verified_on,omitempty"`

	// The totals and StorageCosts above are net of the contract pricing
	// (#1391). Each _list_net is that figure at list prices and net, and the
	// savings; StorageCostsListNet is keyed as StorageCosts is.
	TotalUploadCostListNet  pricing.Amount            `json:"total_upload_cost_list_net"`
	TotalMonthlyCostListNet pricing.Amount            `json:"total_monthly_cost_list_net"`
	TotalAnnualCostListNet  pricing.Amount            `json:"total_annual_cost_list_net"`
	StorageCostsListNet     map[string]pricing.Amount `json:"storage_costs_list_net"`
	// DiscountsApplied names the discounts and price overrides that changed a
	// price, in the order first applied.
	DiscountsApplied []string `json:"discounts_applied,omitempty"`
}

// breakdownKey is class's key in a CostBreakdown's JSON.
func breakdownKey(class config.StorageClass) string {
	return strings.ToLower(string(class))
}

// setListNet fills net's _list_net figures from list, the same estimate at
// list prices.
func (net *CostEstimate) setListNet(list *CostEstimate) {
	net.TotalUploadCostListNet = pricing.NewAmount(list.TotalUploadCost, net.TotalUploadCost)
	net.TotalMonthlyCostListNet = pricing.NewAmount(list.TotalMonthlyCost, net.TotalMonthlyCost)
	net.TotalAnnualCostListNet = pricing.NewAmount(list.TotalAnnualCost, net.TotalAnnualCost)
	net.StorageCostsListNet = map[string]pricing.Amount{"total": pricing.NewAmount(list.StorageCosts.Total, net.StorageCosts.Total)}
	for _, class := range pricingfallback.Classes() {
		net.StorageCostsListNet[breakdownKey(class)] = pricing.NewAmount(list.StorageCosts.For(class), net.StorageCosts.For(class))
	}
}

// CostBreakdown shows costs by storage class
type CostBreakdown struct {
	Standard           float64 `json:"standard"`
	StandardIA         float64 `json:"standard_ia"`
	OneZoneIA          float64 `json:"onezone_ia"`
	IntelligentTiering float64 `json:"intelligent_tiering"`
	GlacierIR          float64 `json:"glacier_ir"`
	Glacier            float64 `json:"glacier"`
	DeepArchive        float64 `json:"deep_archive"`
	Total              float64 `json:"total"`
}

// set records cost under its storage class and adds it to Total.
func (b *CostBreakdown) set(class config.StorageClass, cost float64) {
	switch class {
	case config.StorageClassStandard:
		b.Standard = cost
	case config.StorageClassStandardIA:
		b.StandardIA = cost
	case config.StorageClassOneZoneIA:
		b.OneZoneIA = cost
	case config.StorageClassIntelligentTiering:
		b.IntelligentTiering = cost
	case config.StorageClassGlacierIR:
		b.GlacierIR = cost
	case config.StorageClassGlacier:
		b.Glacier = cost
	case config.StorageClassDeepArchive:
		b.DeepArchive = cost
	default:
		return
	}
	b.Total += cost
}

// For returns the cost recorded for a storage class.
func (b CostBreakdown) For(class config.StorageClass) float64 {
	switch class {
	case config.StorageClassStandard:
		return b.Standard
	case config.StorageClassStandardIA:
		return b.StandardIA
	case config.StorageClassOneZoneIA:
		return b.OneZoneIA
	case config.StorageClassIntelligentTiering:
		return b.IntelligentTiering
	case config.StorageClassGlacierIR:
		return b.GlacierIR
	case config.StorageClassGlacier:
		return b.Glacier
	case config.StorageClassDeepArchive:
		return b.DeepArchive
	default:
		return 0
	}
}

// Recommendation represents a cost optimization suggestion
type Recommendation struct {
	Type             string  `json:"type"`              // "storage_class", "lifecycle", "compression"
	Description      string  `json:"description"`       // Human-readable description
	EstimatedSavings float64 `json:"estimated_savings"` // Monthly savings in USD
	Confidence       float64 `json:"confidence"`        // Confidence level (0.0-1.0)
	Impact           string  `json:"impact"`            // "low", "medium", "high"
}

// EstimateArchives calculates costs for a set of archives, the chunks of an
// upload: net of c's contract pricing, each total with its list price beside
// (#1391). Each chunk's requests are those upload sends it with (#1529): one
// PutObject under 16 MiB, else a multipart upload of 64 MiB parts.
func (c *Calculator) EstimateArchives(ctx context.Context, archives []s3.Archive) (*CostEstimate, error) {
	return c.estimateUpload(ctx, archives, false)
}

// EstimateDirectFiles is EstimateArchives for a direct upload, archives being
// its files: each is stored with one PutObject, whatever its size (#1529).
func (c *Calculator) EstimateDirectFiles(ctx context.Context, files []s3.Archive) (*CostEstimate, error) {
	return c.estimateUpload(ctx, files, true)
}

// Upload modes, CostEstimate.UploadMode.
const (
	// UploadModeChunked is an upload of chunks: each a PutObject under 16 MiB,
	// else a multipart upload of 64 MiB parts.
	UploadModeChunked = "chunked"
	// UploadModeDirect is a direct upload: each file one PutObject.
	UploadModeDirect = "direct"
)

// estimateUpload is EstimateArchives, or with direct EstimateDirectFiles.
func (c *Calculator) estimateUpload(ctx context.Context, archives []s3.Archive, direct bool) (*CostEstimate, error) {
	net, err := c.estimateArchives(ctx, archives, direct)
	if err != nil {
		return nil, err
	}
	net.UploadMode = UploadModeChunked
	if direct {
		net.UploadMode = UploadModeDirect
	}
	list := net
	if !c.contract.Empty() {
		if list, err = c.withoutContract().estimateArchives(ctx, archives, direct); err != nil {
			return nil, err
		}
	}
	net.setListNet(list)
	net.DiscountsApplied = c.DiscountsApplied()
	return net, nil
}

// estimateArchives is estimateUpload without the list prices.
func (c *Calculator) estimateArchives(ctx context.Context, archives []s3.Archive, direct bool) (*CostEstimate, error) {
	estimate := &CostEstimate{
		Region:       c.region,
		CalculatedAt: time.Now(),
		ArchiveCount: len(archives),
	}

	var totalSizeBytes int64
	for _, archive := range archives {
		totalSizeBytes += archive.Size
	}
	estimate.TotalSizeGB = float64(totalSizeBytes) / (1024 * 1024 * 1024)

	// Price the whole set in every modelled class, for the comparison table.
	for _, storageClass := range pricingfallback.Classes() {
		// #451: S3 data transfer IN (upload/ingress) is FREE — only storage,
		// requests, and transfer OUT (egress/retrieval) are billed. The upload
		// estimate must not charge for ingress; egress is modeled separately for
		// the retrieval path (calculateRestoreCost). The one-time upload cost is
		// the request cost alone: every archive's requests (#1529).
		estimate.StorageCosts.set(storageClass, c.calculateStorageCost(ctx, estimate.TotalSizeGB, storageClass))
		estimate.TransferCosts.set(storageClass, 0.0)
		estimate.RequestCosts.set(storageClass, c.uploadRequestCost(ctx, storageClass, archiveRequests(storageClass, archives, direct)))
	}

	// #995: the totals are priced in the class each archive is stored in. They
	// used to be the cheapest of four classes whatever the archives said, so
	// estimate --storage-class changed nothing in the headline. An archive with
	// no class is priced as STANDARD, upload's default.
	bytesByClass := map[config.StorageClass]int64{}
	byClass := map[config.StorageClass][]s3.Archive{}
	var classes []config.StorageClass
	for _, archive := range archives {
		class := archive.StorageClass
		if class == "" {
			class = config.StorageClassStandard
		}
		if _, seen := byClass[class]; !seen {
			classes = append(classes, class)
		}
		bytesByClass[class] += archive.Size
		byClass[class] = append(byClass[class], archive)
	}
	for _, class := range classes {
		sizeGB := float64(bytesByClass[class]) / (1024 * 1024 * 1024)
		estimate.TotalMonthlyCost += c.calculateStorageCost(ctx, sizeGB, class)
		reqs := archiveRequests(class, byClass[class], direct)
		estimate.TotalUploadCost += c.uploadRequestCost(ctx, class, reqs)
		estimate.UploadRequests += int64(reqs.Total())
	}
	if len(classes) == 1 {
		estimate.StorageClass = classes[0]
	}
	estimate.TotalAnnualCost = estimate.TotalMonthlyCost * 12

	// Generate recommendations
	estimate.Recommendations = c.generateRecommendations(archives, estimate)

	estimate.PriceSources = c.PriceSources()
	if estimate.PriceSources.AnyTable() {
		estimate.FallbackVerifiedOn = pricingfallback.VerifiedOn
	}

	return estimate, nil
}

// calculateStorageCost calculates monthly storage cost for given size and
// storage class: live, else from the canonical table (#237), saying so.
func (c *Calculator) calculateStorageCost(ctx context.Context, sizeGB float64, storageClass config.StorageClass) float64 {
	return sizeGB * c.StorageRate(ctx, storageClass).Net
}

// StorageRate is storageClass's storage price in USD per GB-month, at list and
// net of c's contract: live when c has live prices, else the canonical table's
// (#237), telling c's notify so. A command outside the estimate stack prices
// storage with it rather than a table of its own (#1443).
func (c *Calculator) StorageRate(ctx context.Context, storageClass config.StorageClass) pricing.Rate {
	return c.priceRate(ctx, pricingfallback.ComponentStorage, storageClass, string(storageClass), "",
		func(d *pricing.PriceData) (float64, bool) {
			p, ok := d.StoragePrice[storageClass]
			return p, ok
		}, pricingfallback.StoragePrice(storageClass))
}

// EgressRate is S3's internet egress price in USD per GB, at list and net of
// c's contract (an egress waiver included), from where StorageRate's comes.
func (c *Calculator) EgressRate(ctx context.Context) pricing.Rate {
	return c.priceRate(ctx, pricingfallback.ComponentEgress, "", pricingfallback.EgressKey, "",
		func(d *pricing.PriceData) (float64, bool) { return d.TransferPrice, d.TransferPrice > 0 },
		pricingfallback.InternetEgressUSDPerGB)
}

// calculateRequestCost calculates PUT request costs. Both the live
// PriceData.RequestPrice and the fallback table are USD per 1,000 requests.
func (c *Calculator) calculateRequestCost(ctx context.Context, numRequests int, storageClass config.StorageClass) float64 {
	return (float64(numRequests) / 1000.0) * c.putRequestPrice(ctx, storageClass)
}

// putRequestPrice is the PUT-tier (PUT, COPY, POST, LIST) price per 1,000
// requests of storageClass.
func (c *Calculator) putRequestPrice(ctx context.Context, storageClass config.StorageClass) float64 {
	return c.PutRequestRate(ctx, storageClass).Net
}

// PutRequestRate is storageClass's PUT-tier (PUT, COPY, POST, LIST) price in
// USD per 1,000 requests, at list and net, from where StorageRate's comes.
func (c *Calculator) PutRequestRate(ctx context.Context, storageClass config.StorageClass) pricing.Rate {
	return c.priceRate(ctx, pricingfallback.ComponentRequests, storageClass, string(storageClass)+" PUT", "PUT",
		func(d *pricing.PriceData) (float64, bool) {
			p, ok := d.RequestPrice[storageClass]
			return p, ok
		}, pricingfallback.PutRequestPrice(storageClass))
}

// PartRequestRate is storageClass's price in USD per 1,000 multipart create
// and UploadPart requests (pricingfallback.VerbPart), at list and net, from
// where StorageRate's comes (#1529). Only DEEP_ARCHIVE has a price of its own
// for them; every other class's is its PUT price.
func (c *Calculator) PartRequestRate(ctx context.Context, storageClass config.StorageClass) pricing.Rate {
	return c.priceRate(ctx, pricingfallback.ComponentRequests, storageClass, string(storageClass)+" "+pricingfallback.VerbPart,
		pricingfallback.VerbPart,
		func(d *pricing.PriceData) (float64, bool) {
			p, ok := d.PartRequestPrice[storageClass]
			return p, ok
		}, pricingfallback.PartRequestPrice(storageClass))
}

// uploadRequestCost is the net cost of reqs in storageClass: the PUTs at its
// PUT price and the parts at its part price (#1529).
func (c *Calculator) uploadRequestCost(ctx context.Context, storageClass config.StorageClass, reqs pricingfallback.UploadRequests) float64 {
	cost := reqs.Puts / 1000 * c.putRequestPrice(ctx, storageClass)
	if reqs.Parts > 0 {
		cost += reqs.Parts / 1000 * c.PartRequestRate(ctx, storageClass).Net
	}
	return cost
}

// archiveRequests is the requests upload sends archives with in storageClass
// (#1529): one PutObject a file for a direct upload; for chunks, one
// PutObject under pricingfallback.MultipartThresholdBytes, else a multipart
// upload of pricingfallback.UploadPartBytes parts.
func archiveRequests(storageClass config.StorageClass, archives []s3.Archive, direct bool) pricingfallback.UploadRequests {
	if direct {
		return pricingfallback.UploadRequests{Puts: float64(len(archives))}
	}
	var reqs pricingfallback.UploadRequests
	for _, a := range archives {
		reqs = reqs.Plus(pricingfallback.RequestsToUpload(storageClass, 1, float64(a.Size)))
	}
	return reqs
}

// generateRecommendations creates cost optimization recommendations
func (c *Calculator) generateRecommendations(archives []s3.Archive, estimate *CostEstimate) []Recommendation {
	var recommendations []Recommendation

	// Recommend Deep Archive for large archives with archival access pattern
	for _, archive := range archives {
		if archive.Size > 1024*1024*1024 && archive.AccessPattern == "archive" { // > 1GB
			sizeGB := float64(archive.Size) / (1024 * 1024 * 1024)
			monthlySavings := sizeGB * (pricingfallback.StoragePrice(config.StorageClassStandard) -
				pricingfallback.StoragePrice(config.StorageClassDeepArchive))

			if monthlySavings > 1.0 { // Only recommend if saves > $1/month
				recommendations = append(recommendations, Recommendation{
					Type:             "storage_class",
					Description:      fmt.Sprintf("Move large archive to Deep Archive (%.1f GB)", sizeGB),
					EstimatedSavings: monthlySavings,
					Confidence:       0.9,
					Impact:           "high",
				})
			}
		}
	}

	// Recommend Intelligent Tiering for unknown access patterns
	if estimate.TotalSizeGB > 10 { // Only for substantial data
		unknownPatternCount := 0
		for _, archive := range archives {
			if archive.AccessPattern == "" || archive.AccessPattern == "unknown" {
				unknownPatternCount++
			}
		}

		if float64(unknownPatternCount)/float64(len(archives)) > 0.5 { // > 50% unknown patterns
			recommendations = append(recommendations, Recommendation{
				Type:             "storage_class",
				Description:      "Enable Intelligent Tiering for automatic cost optimization",
				EstimatedSavings: estimate.TotalSizeGB * 0.005, // Estimated 5% savings
				Confidence:       0.7,
				Impact:           "medium",
			})
		}
	}

	// Recommend lifecycle policies for long-term retention
	longTermCount := 0
	for _, archive := range archives {
		if archive.RetentionDays > 365 {
			longTermCount++
		}
	}

	if longTermCount > 0 {
		recommendations = append(recommendations, Recommendation{
			Type:             "lifecycle",
			Description:      "Set up lifecycle policies to automatically transition to cheaper storage",
			EstimatedSavings: estimate.TotalSizeGB * 0.01, // Estimated 10% savings
			Confidence:       0.8,
			Impact:           "high",
		})
	}

	return recommendations
}

// ComparisonEstimate represents naive vs CargoShip chunking cost comparison
// Issue #169: Show chunking benefits in cost estimates
type ComparisonEstimate struct {
	NaiveUploadCost   *CostEstimate    `json:"naive_upload_cost"`
	ChunkedUploadCost *CostEstimate    `json:"chunked_upload_cost"`
	SavingsBreakdown  SavingsBreakdown `json:"savings_breakdown"`
	Recommendations   []string         `json:"recommendations"`
	FileStats         FileStatistics   `json:"file_stats"`
	TCOScenarios      []TCOScenario    `json:"tco_scenarios,omitempty"` // Issue #169 Phase 3: Archive tier TCO scenarios
	// PerObjectBounded says the objects' sizes weren't given, so each
	// side's per-object charges are bounds (#2469): the 128 KB minimum and
	// INTELLIGENT_TIERING's monitoring fee are the least S3 can bill the
	// files, and the most it can bill the chunks. The savings are then the
	// least the chunks can save. Without it, each object is billed by its
	// size (EstimateWithComparisonOfSizes).
	PerObjectBounded bool `json:"per_object_bounded,omitempty"`
}

// SavingsBreakdown shows cost savings from chunking. A month's savings are
// the recurring ones, storage and monitoring; the upload's requests are
// paid once, so they are saved once, in the first year (#2522).
type SavingsBreakdown struct {
	MinimumSizePenaltySaved float64 `json:"minimum_size_penalty_saved"`
	// RequestCostSaved is the one-time saving on the upload's requests.
	RequestCostSaved    float64 `json:"request_cost_saved"`
	MonitoringCostSaved float64 `json:"monitoring_cost_saved"`
	// TotalMonthlySavings is the saving each month: the naive layout's
	// monthly cost, its storage and monitoring, less the chunked one's. It
	// has no upload in it, nor the GET and LIST savings, which are of an
	// access pattern the comparison assumes (#2544's review, P2).
	TotalMonthlySavings float64 `json:"total_monthly_savings"`
	// SavingsPercentage is AnnualSavings as a percentage of the naive
	// layout's first-year cost: 12 months and the upload.
	SavingsPercentage float64 `json:"savings_percentage"`
	// AnnualSavings is the first year's saving: 12 months of
	// TotalMonthlySavings and the one-time RequestCostSaved. Each year after
	// saves 12 × TotalMonthlySavings. Before #2522 it was 12 times the
	// monthly savings with the upload in them, counting it 12 times.
	AnnualSavings float64 `json:"annual_savings"`

	// Issue #169 Phase 2: Detailed request cost savings
	PutRequestsSaved     int     `json:"put_requests_saved"`
	GetRequestsSaved     int     `json:"get_requests_saved"`
	ListRequestsSaved    int     `json:"list_requests_saved"`
	GetRequestCostSaved  float64 `json:"get_request_cost_saved"`
	ListRequestCostSaved float64 `json:"list_request_cost_saved"`
}

// FileStatistics provides file count and size information
type FileStatistics struct {
	TotalFiles        int     `json:"total_files"`
	TotalSizeGB       float64 `json:"total_size_gb"`
	AverageFileSizeKB float64 `json:"average_file_size_kb"`
	EstimatedChunks   int     `json:"estimated_chunks"`
}

// RequestCostBreakdown shows costs by request type
// Issue #169 Phase 2: Comprehensive request tracking
type RequestCostBreakdown struct {
	// Upload costs
	PutRequests    int     `json:"put_requests"`
	PutRequestCost float64 `json:"put_request_cost"`

	// Retrieval costs (for TCO analysis)
	GetRequests    int     `json:"get_requests"`
	GetRequestCost float64 `json:"get_request_cost"`

	// Listing costs
	ListRequests    int     `json:"list_requests"`
	ListRequestCost float64 `json:"list_request_cost"`

	// Lifecycle costs
	LifecycleTransitions    int     `json:"lifecycle_transitions"`
	LifecycleTransitionCost float64 `json:"lifecycle_transition_cost"`

	// Deletion tracking (free, but informative)
	DeleteRequests int `json:"delete_requests"`

	// Total request cost
	TotalRequestCost float64 `json:"total_request_cost"`
}

// RestoreCostBreakdown shows Glacier/Deep Archive restore costs
// Issue #169 Phase 3: Archive tier cost modeling
type RestoreCostBreakdown struct {
	// Restore tier (Expedited, Standard, Bulk)
	RestoreTier string `json:"restore_tier"`

	// Number of restore requests
	RestoreRequests int `json:"restore_requests"`

	// Restore request cost (per-request fee)
	RestoreRequestCost float64 `json:"restore_request_cost"`

	// Data size being restored (GB)
	RestoreSizeGB float64 `json:"restore_size_gb"`

	// Restore per-GB cost
	RestorePerGBCost float64 `json:"restore_per_gb_cost"`

	// Days the restored copy is kept
	RestoreDays int `json:"restore_days"`

	// Cost of temporary storage for restored data
	TemporaryStorageCost float64 `json:"temporary_storage_cost"`

	// Total restore cost
	TotalRestoreCost float64 `json:"total_restore_cost"`
}

// EarlyDeletionPenalty calculates costs for deleting before minimum duration
// Issue #169 Phase 3: Early deletion penalties
type EarlyDeletionPenalty struct {
	// Storage class being deleted from
	StorageClass config.StorageClass `json:"storage_class"`

	// Minimum storage duration (days)
	MinimumDays int `json:"minimum_days"`

	// Actual days stored before deletion
	ActualDays int `json:"actual_days"`

	// Remaining days (charged as penalty)
	RemainingDays int `json:"remaining_days"`

	// Data size (GB)
	SizeGB float64 `json:"size_gb"`

	// Penalty cost (prorated for remaining days)
	PenaltyCost float64 `json:"penalty_cost"`
}

// TCOScenario represents a Total Cost of Ownership scenario with different retrieval patterns
// Issue #169 Phase 3: Archive tier cost modeling
type TCOScenario struct {
	// Scenario name
	Name string `json:"name"`

	// Scenario description
	Description string `json:"description"`

	// Number of retrievals per year
	RetrievalsPerYear int `json:"retrievals_per_year"`

	// Percentage of data retrieved each time (0.0-1.0)
	RetrievalPercentage float64 `json:"retrieval_percentage"`

	// Restore tier to use (Expedited, Standard, Bulk)
	RestoreTier string `json:"restore_tier"`

	// Total annual cost (storage + all operations)
	AnnualCost float64 `json:"annual_cost"`

	// Cost breakdown
	StorageCost    float64 `json:"storage_cost"`    // Monthly storage
	UploadCost     float64 `json:"upload_cost"`     // One-time upload
	RetrievalCost  float64 `json:"retrieval_cost"`  // Annual retrieval
	MonitoringCost float64 `json:"monitoring_cost"` // Monthly monitoring (if applicable)
}

// Minimum billable object sizes, the INTELLIGENT_TIERING monitoring fee, and
// GET and LIST prices by class come from the canonical table in
// pkg/aws/pricingfallback (#1276, #1291): this package kept its own copies,
// which had drifted from the others (#237).

// Request cost constants (per 1000 requests)
// Issue #169 Phase 2: Comprehensive request tracking
const (
	// Lifecycle transition request cost per 1000 requests
	LifecycleTransitionCost = 0.01

	// DELETE request cost (free, but we track count for completeness)
	DeleteRequestCost = 0.0
)

// Glacier restore costs (Issue #169 Phase 3), from the canonical table (#237).
// DEEP_ARCHIVE's restore requests were 4x (standard) and 10x (bulk) too low,
// and GLACIER's bulk restore requests are free (#1391).
const (
	// Glacier restore request costs (per 1000 requests)
	GlacierRestoreRequestExpedited = pricingfallback.GlacierRestoreRequestExpedited
	GlacierRestoreRequestStandard  = pricingfallback.GlacierRestoreRequestStandard
	GlacierRestoreRequestBulk      = pricingfallback.GlacierRestoreRequestBulk

	// Glacier restore per-GB costs (for temporary copy)
	GlacierRestorePerGBExpedited = pricingfallback.GlacierRetrievalPerGBExpedited
	GlacierRestorePerGBStandard  = pricingfallback.GlacierRetrievalPerGBStandard
	GlacierRestorePerGBBulk      = pricingfallback.GlacierRetrievalPerGBBulk

	// Deep Archive restore request costs (per 1000 requests)
	DeepArchiveRestoreRequestStandard = pricingfallback.DeepArchiveRestoreRequestStandard
	DeepArchiveRestoreRequestBulk     = pricingfallback.DeepArchiveRestoreRequestBulk

	// Deep Archive restore per-GB costs
	DeepArchiveRestorePerGBStandard = pricingfallback.DeepArchiveRetrievalPerGBStandard
	DeepArchiveRestorePerGBBulk     = pricingfallback.DeepArchiveRetrievalPerGBBulk
)

// Minimum storage duration requirements (in days): early deletion incurs
// prorated charges for the remaining days (#169 Phase 3). They are the one
// table in pricingfallback (#237, #1472), which the accrual ledger reads too.
const (
	MinStorageDurationStandardIA  = pricingfallback.MinStorageDaysStandardIA
	MinStorageDurationOneZoneIA   = pricingfallback.MinStorageDaysOneZoneIA
	MinStorageDurationGlacierIR   = pricingfallback.MinStorageDaysGlacierIR
	MinStorageDurationGlacier     = pricingfallback.MinStorageDaysGlacier
	MinStorageDurationDeepArchive = pricingfallback.MinStorageDaysDeepArchive
)

// EstimateWithComparison calculates naive vs chunking cost comparison
// Issue #169: Show chunking benefits in cost estimates. It assumes a chunk of
// 100 files; EstimateWithComparisonForChunks takes the chunk count.
func (c *Calculator) EstimateWithComparison(
	ctx context.Context,
	fileCount int,
	totalSizeGB float64,
	storageClass config.StorageClass,
) (*ComparisonEstimate, error) {
	return c.EstimateWithComparisonForChunks(ctx, fileCount, 0, totalSizeGB, storageClass)
}

// EstimateWithComparisonForChunks is EstimateWithComparison for fileCount
// files packed into chunkCount chunks, the count upload would pack them into
// (#1529). A chunkCount of 0 or less assumes 100 files a chunk. The objects'
// sizes aren't given, so each side's per-object charges are bounds (#2469):
// the files are billed the least S3 can bill them, and the chunks the most
// (pricingfallback.BilledObjectsAtLeast and BilledObjectsAtMost), so the
// comparison never claims more savings than S3 would give, and
// PerObjectBounded says so. EstimateWithComparisonOfSizes takes the sizes.
func (c *Calculator) EstimateWithComparisonForChunks(
	ctx context.Context,
	fileCount, chunkCount int,
	totalSizeGB float64,
	storageClass config.StorageClass,
) (*ComparisonEstimate, error) {
	return c.estimateWithComparison(ctx, fileCount, chunkCount, totalSizeGB, storageClass, nil)
}

// ComparisonSizes is, of each side a comparison prices, its objects under
// 128 KB, counted from their sizes (pricingfallback.SmallObjects): the
// files, a naive upload's objects, and the chunks (#2444, #2469).
type ComparisonSizes struct {
	Files, Chunks pricingfallback.SmallObjects
}

// EstimateWithComparisonOfSizes is EstimateWithComparisonForChunks with each
// object billed as S3 bills it, by its size, as sizes says which are small
// (#2444, #2469): the 128 KB minimum of STANDARD_IA, ONEZONE_IA and
// GLACIER_IR on each small one, and INTELLIGENT_TIERING's monitoring fee on
// each of the others. 1,000 files of 4 KB beside 10 of 10 MB average about
// 105 KB, so by their average all 1,010 were billed at 128 KB in STANDARD_IA,
// ONEZONE_IA or GLACIER_IR, where S3 bills the 1,000 so, and none paid the fee
// in INTELLIGENT_TIERING, where S3 charges it on the 10.
func (c *Calculator) EstimateWithComparisonOfSizes(
	ctx context.Context,
	fileCount, chunkCount int,
	totalSizeGB float64,
	storageClass config.StorageClass,
	sizes ComparisonSizes,
) (*ComparisonEstimate, error) {
	return c.estimateWithComparison(ctx, fileCount, chunkCount, totalSizeGB, storageClass, &sizes)
}

// estimateWithComparison is EstimateWithComparisonOfSizes, with sizes nil
// when the objects' sizes aren't known.
func (c *Calculator) estimateWithComparison(
	ctx context.Context,
	fileCount, chunkCount int,
	totalSizeGB float64,
	storageClass config.StorageClass,
	sizes *ComparisonSizes,
) (*ComparisonEstimate, error) {
	// Calculate file statistics. No files have no average: 0/0 was NaN, which
	// JSON can't encode (#1445).
	var avgFileSizeKB float64
	if fileCount > 0 {
		avgFileSizeKB = (totalSizeGB * 1024 * 1024) / float64(fileCount)
	}

	if chunkCount <= 0 {
		// Estimate chunk count (assume 100 files per chunk)
		filesPerChunk := 100
		chunkCount = max((fileCount+filesPerChunk-1)/filesPerChunk, 1)
	}

	fileStats := FileStatistics{
		TotalFiles:        fileCount,
		TotalSizeGB:       totalSizeGB,
		AverageFileSizeKB: avgFileSizeKB,
		EstimatedChunks:   chunkCount,
	}

	// #2469: what S3 bills each side's objects, the 128 KB minimum and the
	// monitoring fee included, by each object's size where sizes says which
	// are small; else the least it can bill the files and the most the
	// chunks, so the comparison never claims more savings than S3 would give.
	bytes := int64(math.Round(totalSizeGB * (1 << 30)))
	files, chunks := int64(max(fileCount, 0)), int64(chunkCount)
	naiveBill, naiveMonitored := pricingfallback.BilledObjectsAtLeast(storageClass, files, bytes)
	chunkBill, chunkMonitored := pricingfallback.BilledObjectsAtMost(storageClass, chunks, bytes)
	if sizes != nil {
		smallFiles, smallChunks := sizes.Files, sizes.Chunks
		naiveBill, naiveMonitored = pricingfallback.BilledObjects(storageClass, files, bytes, &smallFiles, files, bytes)
		chunkBill, chunkMonitored = pricingfallback.BilledObjects(storageClass, chunks, bytes, &smallChunks, chunks, bytes)
	}

	// Calculate naive upload cost (individual files without chunking)
	naiveCost, err := c.estimateNaiveUploadCost(ctx, fileCount, totalSizeGB, storageClass, naiveBill, naiveMonitored)
	if err != nil {
		return nil, fmt.Errorf("failed to estimate naive upload cost: %w", err)
	}

	// Calculate chunked upload cost (with CargoShip chunking)
	chunkedCost, err := c.estimateChunkedUploadCost(ctx, chunkCount, totalSizeGB, storageClass, chunkBill, chunkMonitored)
	if err != nil {
		return nil, fmt.Errorf("failed to estimate chunked upload cost: %w", err)
	}

	// Issue #169 Phase 2: Calculate GET and LIST request savings for TCO analysis
	// Assume 10% of files are accessed per month (conservative estimate for cost comparison)
	monthlyAccessRate := 0.1
	naiveGetRequests := int(float64(fileCount) * monthlyAccessRate)
	chunkedGetRequests := int(float64(chunkCount) * monthlyAccessRate)

	// Assume 20 LIST operations per month for bucket management
	naiveListRequests := int(float64(fileCount) / 1000) // 1 LIST per 1000 objects
	if naiveListRequests < 20 {
		naiveListRequests = 20
	}
	chunkedListRequests := int(float64(chunkCount) / 1000) // 1 LIST per 1000 objects
	if chunkedListRequests < 20 {
		chunkedListRequests = 20
	}

	// The GET and LIST savings are the cost of the requests saved. #2537:
	// they were one side's cost less the other's, and Go may fuse the
	// multiplication into the subtraction, so on arm64 20 LISTs less 20
	// were 6e-22 dollars, and "LIST Request Cost Savings: $0.00/month (0
	// requests reduced)" printed.
	getSaved := c.calculateGetRequestCost(ctx, naiveGetRequests-chunkedGetRequests, storageClass)
	listSaved := c.calculateListRequestCost(ctx, naiveListRequests-chunkedListRequests)

	// Calculate savings breakdown. #2522: a month's savings were the naive
	// layout's monthly and one-time costs less the chunked one's, and the
	// annual savings 12 of them, so the upload, paid once, was saved 12
	// times. A month saves the recurring costs; the first year saves 12
	// months and the upload once.
	naiveFirstYear := 12*naiveCost.TotalMonthlyCost + naiveCost.TotalUploadCost

	// The monthly difference is the minimum-size penalty plus the monitoring
	// fee; report them apart.
	monitoringSaved := c.MonitoringAmount(storageClass, naiveMonitored).NetCost -
		c.MonitoringAmount(storageClass, chunkMonitored).NetCost
	savings := SavingsBreakdown{
		MinimumSizePenaltySaved: naiveCost.TotalMonthlyCost - chunkedCost.TotalMonthlyCost - monitoringSaved,
		RequestCostSaved:        naiveCost.TotalUploadCost - chunkedCost.TotalUploadCost,
		MonitoringCostSaved:     monitoringSaved,
		TotalMonthlySavings:     naiveCost.TotalMonthlyCost - chunkedCost.TotalMonthlyCost,

		// Issue #169 Phase 2: Detailed request savings
		PutRequestsSaved:     int(naiveCost.UploadRequests - chunkedCost.UploadRequests), // #1529: the chunks' multipart requests too
		GetRequestsSaved:     naiveGetRequests - chunkedGetRequests,
		ListRequestsSaved:    naiveListRequests - chunkedListRequests,
		GetRequestCostSaved:  getSaved,
		ListRequestCostSaved: listSaved,
	}

	savings.AnnualSavings = 12*savings.TotalMonthlySavings + savings.RequestCostSaved
	if naiveFirstYear > 0 {
		savings.SavingsPercentage = (savings.AnnualSavings / naiveFirstYear) * 100
	}

	// Generate recommendations
	recommendations := c.generateChunkingRecommendations(fileStats, storageClass, savings, naiveCost.UploadRequests,
		c.MonitoringAmount(storageClass, naiveMonitored).NetCost, c.MonitoringAmount(storageClass, chunkMonitored).NetCost,
		sizes == nil)

	// Issue #169 Phase 3: Generate TCO scenarios for archive tiers
	var tcoScenarios []TCOScenario
	if storageClass == config.StorageClassGlacier || storageClass == config.StorageClassDeepArchive {
		tcoScenarios = c.generateTCOScenarios(ctx, storageClass, totalSizeGB, fileCount, naiveCost.TotalUploadCost)
	}

	comparison := &ComparisonEstimate{
		NaiveUploadCost:   naiveCost,
		ChunkedUploadCost: chunkedCost,
		SavingsBreakdown:  savings,
		Recommendations:   recommendations,
		FileStats:         fileStats,
		TCOScenarios:      tcoScenarios,
		PerObjectBounded:  sizes == nil,
	}

	return comparison, nil
}

// estimateNaiveUploadCost calculates cost for uploading individual files
// without chunking: billed, the storage S3 bills them, and monitored of them
// monitored by INTELLIGENT_TIERING (#2469).
func (c *Calculator) estimateNaiveUploadCost(
	ctx context.Context,
	fileCount int,
	totalSizeGB float64,
	storageClass config.StorageClass,
	billed pricingfallback.BilledStorage,
	monitored int64,
) (*CostEstimate, error) {
	estimate := &CostEstimate{
		Region:       c.region,
		CalculatedAt: time.Now(),
		ArchiveCount: fileCount,
		TotalSizeGB:  totalSizeGB,
	}

	// Storage as S3 bills one object a file: the class's minimum billable
	// size, or GLACIER's and DEEP_ARCHIVE's overhead on every object (#1445).
	storageCost := c.billedAmount(ctx, storageClass, billed).NetCost

	// Calculate request cost (one PUT per file, as a direct upload sends them)
	requestCost := c.calculateRequestCost(ctx, fileCount, storageClass)

	// INTELLIGENT_TIERING monitoring fee, for objects of at least 128 KB (#1276).
	monitoring := c.MonitoringAmount(storageClass, monitored).NetCost

	// Assign costs to estimate
	estimate.TotalMonthlyCost = storageCost + monitoring
	estimate.TotalUploadCost = requestCost
	estimate.UploadRequests = int64(fileCount)
	estimate.TotalAnnualCost = estimate.TotalMonthlyCost * 12

	return estimate, nil
}

// estimateChunkedUploadCost calculates cost for uploading with CargoShip
// chunking: billed, the storage S3 bills the chunks, and monitored of them
// monitored by INTELLIGENT_TIERING (#2469).
func (c *Calculator) estimateChunkedUploadCost(
	ctx context.Context,
	chunkCount int,
	totalSizeGB float64,
	storageClass config.StorageClass,
	billed pricingfallback.BilledStorage,
	monitored int64,
) (*CostEstimate, error) {
	estimate := &CostEstimate{
		Region:       c.region,
		CalculatedAt: time.Now(),
		ArchiveCount: chunkCount,
		TotalSizeGB:  totalSizeGB,
	}

	// Storage as S3 bills the chunks: large chunks pay no minimum size, but
	// each GLACIER or DEEP_ARCHIVE chunk carries the 40 KB overhead (#1445).
	var avgChunkKB float64
	if chunkCount > 0 {
		avgChunkKB = totalSizeGB * 1024 * 1024 / float64(chunkCount)
	}
	storageCost := c.billedAmount(ctx, storageClass, billed).NetCost

	// The requests upload sends the chunks with: one PutObject under 16 MiB,
	// else a multipart upload of 64 MiB parts (#1529). It was one PUT a chunk.
	reqs := pricingfallback.RequestsToUpload(storageClass, int64(chunkCount), avgChunkKB*1024)
	requestCost := c.uploadRequestCost(ctx, storageClass, reqs)

	// INTELLIGENT_TIERING monitoring fee, per chunk rather than per file (#1276).
	monitoring := c.MonitoringAmount(storageClass, monitored).NetCost

	// Assign costs to estimate
	estimate.TotalMonthlyCost = storageCost + monitoring
	estimate.TotalUploadCost = requestCost
	estimate.UploadRequests = int64(reqs.Total())
	estimate.TotalAnnualCost = estimate.TotalMonthlyCost * 12

	return estimate, nil
}

// BilledStorage is a month of storage of objects objects totalling sizeGB,
// averaging avgObjectKB, in storageClass, as S3 bills it, at list and net of
// c's contract (pricingfallback.BilledStorageGB, #1445): each object billed at
// least the class's minimum size, and GLACIER's and DEEP_ARCHIVE's 40 KB on
// every object, 32 KB at the class's price and 8 KB at STANDARD's.
func (c *Calculator) BilledStorage(ctx context.Context, storageClass config.StorageClass, objects int, sizeGB, avgObjectKB float64) pricing.Amount {
	return c.billedAmount(ctx, storageClass, pricingfallback.BilledStorageGB(storageClass, objects, sizeGB, avgObjectKB))
}

// billedAmount is a month of b, storage S3 bills in storageClass, at list
// and net of c's contract: its ClassGB at the class's price, and its
// StandardGB, GLACIER's and DEEP_ARCHIVE's 8 KB an object, at STANDARD's.
func (c *Calculator) billedAmount(ctx context.Context, storageClass config.StorageClass, b pricingfallback.BilledStorage) pricing.Amount {
	a := c.StorageRate(ctx, storageClass).Cost(b.ClassGB)
	if b.StandardGB > 0 {
		a = a.Plus(c.StorageRate(ctx, config.StorageClassStandard).Cost(b.StandardGB))
	}
	return a
}

// calculateChargedSize calculates actual charged size considering the class's
// minimum billable object size, from the canonical table (#1276). It models
// GLACIER's and DEEP_ARCHIVE's overhead as a minimum; BilledStorage prices it
// as S3 bills it.
func (c *Calculator) calculateChargedSize(fileCount int, totalSizeGB float64, storageClass config.StorageClass, avgFileSizeKB float64) float64 {
	return pricingfallback.ChargedSizeGB(storageClass, fileCount, totalSizeGB, avgFileSizeKB)
}

// monitoringCost is the monthly INTELLIGENT_TIERING monitoring fee for objects
// objects totalling totalSizeGB, monitored of them monitored, or, nil, all or
// none by their average size (pricingfallback.MonitoringCost). The fee is the
// table's: CargoShip doesn't read it from the Price List.
func (c *Calculator) monitoringCost(storageClass config.StorageClass, objects int, totalSizeGB float64, monitored *int64) float64 {
	if monitored != nil {
		return c.MonitoringAmount(storageClass, *monitored).NetCost
	}
	return c.monitoringAmount(storageClass, objects, totalSizeGB).NetCost
}

// monitoringAmount is the monthly INTELLIGENT_TIERING monitoring fee for
// objects objects totalling totalSizeGB, charged on all of them or none by
// their average size (pricingfallback.MonitoringCost), at list and net.
func (c *Calculator) monitoringAmount(storageClass config.StorageClass, objects int, totalSizeGB float64) pricing.Amount {
	if objects <= 0 {
		return pricing.Amount{}
	}
	if pricingfallback.MonitoringCost(storageClass, objects, totalSizeGB*1024*1024/float64(objects)) == 0 {
		return pricing.Amount{}
	}
	return c.MonitoringAmount(storageClass, int64(objects))
}

// MonitoringAmount is the monthly INTELLIGENT_TIERING monitoring fee for
// monitored objects in storageClass, those of 128 KB or more, at list and
// net of c's contract: 0 in any other class (#2444). The fee is the
// table's, which CargoShip doesn't read from the Price List, said once as
// a fallback.
func (c *Calculator) MonitoringAmount(storageClass config.StorageClass, monitored int64) pricing.Amount {
	fee := pricingfallback.MonitoringCostOf(storageClass, monitored)
	if fee == 0 {
		return pricing.Amount{}
	}
	c.fellBack(pricingfallback.Fallback{Class: storageClass, Component: pricingfallback.ComponentMonitoring,
		Region: c.region, Reason: pricingfallback.ReasonNotRead}, string(storageClass))
	// #1391: net of the contract, per 1,000 monitored objects.
	r := c.rate(storageClass, pricingfallback.ComponentMonitoring, "", pricingfallback.IntelligentTieringMonitoringFee)
	if r.Override {
		c.record(pricingfallback.ComponentMonitoring, string(storageClass), pricingfallback.SourceCustom)
	}
	return r.Cost(fee / pricingfallback.IntelligentTieringMonitoringFee)
}

// calculateGetRequestCost calculates GET request costs based on storage class:
// live, else from the canonical table, whose copy in this package priced
// DEEP_ARCHIVE reads apart from the others (#1276).
// Issue #169 Phase 2: Comprehensive request tracking
func (c *Calculator) calculateGetRequestCost(ctx context.Context, numRequests int, storageClass config.StorageClass) float64 {
	return (float64(numRequests) / 1000.0) * c.getRequestRate(ctx, storageClass).Net
}

// getRequestRate is storageClass's GET-tier (GET, SELECT and the other
// non-PUT-tier requests) price per 1,000 requests, at list and net.
func (c *Calculator) getRequestRate(ctx context.Context, storageClass config.StorageClass) pricing.Rate {
	return c.priceRate(ctx, pricingfallback.ComponentRequests, storageClass, string(storageClass)+" GET", "GET",
		func(d *pricing.PriceData) (float64, bool) {
			p, ok := d.GetRequestPrice[storageClass]
			return p, ok
		}, pricingfallback.GetRequestPrice(storageClass))
}

// calculateListRequestCost calculates LIST request costs. S3 bills a LIST at
// STANDARD's PUT-tier rate whatever the class of the objects listed: "LIST
// requests for any storage class are charged at the same rate as S3 Standard
// PUT, COPY, and POST requests" (the S3 pricing page), metered as STANDARD's
// Requests-Tier1. #1291 had priced them at each class's PUT-tier rate, up to
// 10x too high (#1397).
// Issue #169 Phase 2: Comprehensive request tracking
func (c *Calculator) calculateListRequestCost(ctx context.Context, numRequests int) float64 {
	return (float64(numRequests) / 1000.0) * c.listRequestRate(ctx).Net
}

// listRequestRate is a LIST's price per 1,000 requests, at list and net:
// STANDARD's PUT tier (see calculateListRequestCost).
func (c *Calculator) listRequestRate(ctx context.Context) pricing.Rate {
	return c.PutRequestRate(ctx, config.StorageClassStandard)
}

// over says x, a figure worked in floating point, is over threshold by more
// than its last bits (lastBits). The first year's cost and saving are each
// 12 months and the upload, and Go may fuse the multiplication into the
// sum, so a saving of exactly 75% of the cost read 75.000000000000014% on
// one architecture and 75% on the other, and one of exactly $100 read
// $100.00000000000001 (#2556's review).
func over(x, threshold float64) bool { return x-threshold > lastBits(threshold, 1e-6) }

// generateChunkingRecommendations generates cost optimization recommendations
// for chunking. naiveRequests is how many requests a naive upload needs, and
// naiveMonitoring and chunkMonitoring each side's monthly monitoring fees;
// bounded says the files are billed the least S3 can bill them and the
// chunks the most (#2469).
func (c *Calculator) generateChunkingRecommendations(stats FileStatistics, storageClass config.StorageClass, savings SavingsBreakdown,
	naiveRequests int64, naiveMonitoring, chunkMonitoring float64, bounded bool) []string {
	var recommendations []string

	// Savings percentage recommendations. #2522: the percentage is of the
	// first year's cost, the upload's requests counted once.
	if over(savings.SavingsPercentage, 75) {
		recommendations = append(recommendations, "🎉 Excellent! CargoShip chunking saves >75% of this workload's first-year cost")
	} else if over(savings.SavingsPercentage, 50) {
		recommendations = append(recommendations, "✅ Great! CargoShip chunking saves >50% of this workload's first-year cost")
	} else if over(savings.SavingsPercentage, 25) {
		recommendations = append(recommendations, "👍 Good! CargoShip chunking saves >25% of this workload's first-year cost")
	}

	// File size recommendations. #2503: "chunking eliminates 4x minimum size
	// penalty on archive tiers" was said of small files in any class, and
	// STANDARD and INTELLIGENT_TIERING bill no minimum; its "4x" and "2-4x"
	// were written in. It names the class's own minimum, and only where
	// chunking saves storage.
	if minimum := pricingfallback.MinBillableObjectBytes(storageClass); minimum > 0 &&
		stats.AverageFileSizeKB*1024 < pricingfallback.SmallObjectBytes && savings.MinimumSizePenaltySaved > 0 {
		how := fmt.Sprintf("bills each object at least %d KB; chunking stores fewer objects", minimum/1024)
		if minimum != pricingfallback.SmallObjectBytes {
			how = fmt.Sprintf("adds %d KB to each object it stores; chunking adds it to fewer", minimum/1024)
		}
		recommendations = append(recommendations, fmt.Sprintf("💡 Small files (under %d KB average) - %s %s",
			pricingfallback.SmallObjectBytes/1024, storageClass, how))
	}

	// Request cost recommendations. #2503: the comparison's own figures.
	// "reduces PUT requests by 99%" and "reduces monitoring fees by 99.9%"
	// were written in: files packed one to a chunk need no fewer PUTs, and
	// files under 128 KB pay no monitoring fee, where the chunks do.
	// #2517's review: the share reads as CostChange's reductions do, all
	// only of all and never 0.0: rounded down on its own, 9 fewer of 20,010
	// read "0.0% fewer".
	if stats.TotalFiles > 10000 && savings.PutRequestsSaved > 0 && naiveRequests > 0 {
		note, _ := CostChange(float64(naiveRequests), float64(naiveRequests)-float64(savings.PutRequestsSaved), false)
		recommendations = append(recommendations,
			"💡 High file count - chunking needs fewer PUT requests "+note+", saving on request costs")
	}

	// INTELLIGENT_TIERING recommendations
	if storageClass == config.StorageClassIntelligentTiering && stats.TotalFiles > 100000 {
		if note, increase := CostChange(naiveMonitoring, chunkMonitoring, bounded); note != "" && !increase {
			// #2517's review: a saving that reads $0.00 isn't given as one.
			// The saving itself is then under half a cent, so under $0.01;
			// the least it can be, under a cent, says nothing of what it is.
			diff := naiveMonitoring - chunkMonitoring
			saved := fmt.Sprintf("$%.2f/month of monitoring fees", diff)
			if bounded {
				saved = fmt.Sprintf("at least $%.2f/month of monitoring fees", RoundDown(diff, 100))
			}
			if strings.Contains(saved, "$0.00/") {
				saved = "under $0.01/month of monitoring fees"
				if bounded {
					saved = "monitoring fees"
				}
			}
			recommendations = append(recommendations, fmt.Sprintf(
				"💡 INTELLIGENT_TIERING with 100k+ files - chunking saves %s %s", saved, note))
		}
	}

	// Annual savings recommendations. #2522: AnnualSavings is the first
	// year's, the upload saved once; it was 12 uploads' savings. With each
	// side's per-object charges a bound, it is the least the chunks save.
	if over(savings.AnnualSavings, 100) {
		saved := fmt.Sprintf("$%.2f", savings.AnnualSavings)
		if bounded {
			saved = fmt.Sprintf("at least $%.2f", RoundDown(savings.AnnualSavings, 100))
		}
		how := "meaningful cost reduction"
		if over(savings.AnnualSavings, 1000) {
			how = "significant cost reduction!"
		}
		recommendations = append(recommendations, fmt.Sprintf("💰 First-year savings: %s - %s", saved, how))
	}

	return recommendations
}

// calculateRestoreCost calculates Glacier or Deep Archive restore costs
// Issue #169 Phase 3: Archive tier cost modeling
func (c *Calculator) calculateRestoreCost(
	ctx context.Context,
	storageClass config.StorageClass,
	restoreTier string,
	numObjects int,
	sizeGB float64,
	restoreDays int,
) *RestoreCostBreakdown {
	breakdown := &RestoreCostBreakdown{
		RestoreTier:     restoreTier,
		RestoreRequests: numObjects,
		RestoreSizeGB:   sizeGB,
	}

	archive := pricingfallback.NeedsRestore(storageClass)
	if !archive && pricingfallback.RetrievalPricePerGB(storageClass, restoreTier) == 0 {
		// Nothing to restore, and no fee to read it back.
		return breakdown
	}
	// The restore requests (archive classes) and the per-GB retrieval fee,
	// which GLACIER_IR and the IA classes bill on reads too (#1442), through
	// the pricer the restore pre-flight uses, so --max-restore-cost and these
	// estimates agree. #1391: net of the contract pricing. A retrieval_per_gb
	// override replaces the per-GB price, not the requests'.
	rc := c.contract.Retrieval(storageClass, restoreTier, numObjects, sizeGB)
	c.mu.Lock()
	c.applied = pricing.MergeNames(c.applied, rc.Applied...)
	c.mu.Unlock()
	breakdown.RestoreRequestCost = rc.Requests.NetCost
	breakdown.RestorePerGBCost = rc.PerGB.NetCost
	// Restore prices are the table's: CargoShip doesn't read them from the
	// Price List (#1391).
	c.fellBack(pricingfallback.Fallback{Class: storageClass, Component: pricingfallback.ComponentRetrieval,
		Region: c.region, Reason: pricingfallback.ReasonNotRead}, string(storageClass))

	// Calculate temporary storage cost (restored objects stored in STANDARD for access)
	// Assume restored data is kept for specified number of days. Only an
	// archive restore makes a temporary copy.
	breakdown.RestoreDays = restoreDays
	if restoreDays > 0 && archive {
		standardStorageCost := c.calculateStorageCost(ctx, sizeGB, config.StorageClassStandard)
		breakdown.TemporaryStorageCost = standardStorageCost * (float64(restoreDays) / 30.0)
	}

	// Total restore cost
	breakdown.TotalRestoreCost = breakdown.RestoreRequestCost +
		breakdown.RestorePerGBCost +
		breakdown.TemporaryStorageCost

	return breakdown
}

// generateTCOScenarios generates Total Cost of Ownership scenarios with different retrieval patterns
// Issue #169 Phase 3: Archive tier cost modeling
func (c *Calculator) generateTCOScenarios(
	ctx context.Context,
	storageClass config.StorageClass,
	sizeGB float64,
	numObjects int,
	uploadCost float64,
) []TCOScenario {
	var scenarios []TCOScenario

	// Only generate scenarios for archive tiers
	if storageClass != config.StorageClassGlacier && storageClass != config.StorageClassDeepArchive {
		return scenarios
	}

	// Base storage cost (monthly)
	monthlyStorageCost := c.calculateStorageCost(ctx, sizeGB, storageClass)

	// Monitoring fees (if INTELLIGENT_TIERING)
	monthlyMonitoringCost := c.monitoringCost(storageClass, numObjects, sizeGB, nil)

	// Scenario 1: Zero retrievals (pure archival)
	scenarios = append(scenarios, TCOScenario{
		Name:                "Zero Retrievals (Pure Archival)",
		Description:         "Data stored long-term with no retrievals",
		RetrievalsPerYear:   0,
		RetrievalPercentage: 0.0,
		RestoreTier:         "N/A",
		AnnualCost:          (monthlyStorageCost+monthlyMonitoringCost)*12 + uploadCost,
		StorageCost:         monthlyStorageCost * 12,
		UploadCost:          uploadCost,
		RetrievalCost:       0.0,
		MonitoringCost:      monthlyMonitoringCost * 12,
	})

	// Scenario 2: Occasional retrievals (2x/year, 10% of data, Standard restore)
	switch storageClass {
	case config.StorageClassGlacier:
		retrievalSize := sizeGB * 0.1
		retrievalObjects := int(float64(numObjects) * 0.1)
		restoreCost := c.calculateRestoreCost(ctx, storageClass, "Standard", retrievalObjects, retrievalSize, 7)
		annualRetrievalCost := restoreCost.TotalRestoreCost * 2

		scenarios = append(scenarios, TCOScenario{
			Name:                "Occasional Retrievals (2x/year)",
			Description:         "Retrieve 10% of data twice yearly (Standard restore, 7-day access)",
			RetrievalsPerYear:   2,
			RetrievalPercentage: 0.1,
			RestoreTier:         "Standard",
			AnnualCost:          (monthlyStorageCost+monthlyMonitoringCost)*12 + uploadCost + annualRetrievalCost,
			StorageCost:         monthlyStorageCost * 12,
			UploadCost:          uploadCost,
			RetrievalCost:       annualRetrievalCost,
			MonitoringCost:      monthlyMonitoringCost * 12,
		})
	case config.StorageClassDeepArchive:
		retrievalSize := sizeGB * 0.05
		retrievalObjects := int(float64(numObjects) * 0.05)
		restoreCost := c.calculateRestoreCost(ctx, storageClass, "Standard", retrievalObjects, retrievalSize, 7)
		annualRetrievalCost := restoreCost.TotalRestoreCost * 1

		scenarios = append(scenarios, TCOScenario{
			Name:                "Rare Retrievals (1x/year)",
			Description:         "Retrieve 5% of data once yearly (Standard restore, 7-day access)",
			RetrievalsPerYear:   1,
			RetrievalPercentage: 0.05,
			RestoreTier:         "Standard",
			AnnualCost:          (monthlyStorageCost+monthlyMonitoringCost)*12 + uploadCost + annualRetrievalCost,
			StorageCost:         monthlyStorageCost * 12,
			UploadCost:          uploadCost,
			RetrievalCost:       annualRetrievalCost,
			MonitoringCost:      monthlyMonitoringCost * 12,
		})
	}

	// Scenario 3: Frequent retrievals (warning: archive tiers not suitable)
	if storageClass == config.StorageClassGlacier {
		retrievalSize := sizeGB * 0.2
		retrievalObjects := int(float64(numObjects) * 0.2)
		restoreCost := c.calculateRestoreCost(ctx, storageClass, "Bulk", retrievalObjects, retrievalSize, 3)
		annualRetrievalCost := restoreCost.TotalRestoreCost * 10

		scenarios = append(scenarios, TCOScenario{
			Name:                "Frequent Retrievals (10x/year) ⚠️",
			Description:         "Retrieve 20% of data 10x yearly (Bulk restore, 3-day access) - NOT RECOMMENDED",
			RetrievalsPerYear:   10,
			RetrievalPercentage: 0.2,
			RestoreTier:         "Bulk",
			AnnualCost:          (monthlyStorageCost+monthlyMonitoringCost)*12 + uploadCost + annualRetrievalCost,
			StorageCost:         monthlyStorageCost * 12,
			UploadCost:          uploadCost,
			RetrievalCost:       annualRetrievalCost,
			MonitoringCost:      monthlyMonitoringCost * 12,
		})
	}

	return scenarios
}
