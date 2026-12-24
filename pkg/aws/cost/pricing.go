// Package cost provides AWS cost calculation and pricing management for CargoShip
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
package cost

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// PricingManager handles cost calculations with AWS Pricing API integration
type PricingManager struct {
	config     *config.PricingConfig
	pricingAPI pricingAPIClient
	logger     *slog.Logger
	cache      *PricingCache
	mu         sync.RWMutex

	// contract is the user's contract pricing, cost_control.pricing (#1391):
	// every estimate is net of it, with the list figures beside.
	contract *pricelist.Contract

	// warn is told of each price taken from the fallback table: by default
	// pricingfallback.Warn, which prints it on stderr once per run per class,
	// component and reason (#1391, #1445). Once per run, not per lookup
	// (#657): a write-only fleet agent has no pricing:GetProducts by design,
	// and a warning on every lookup made a healthy unattended backup look
	// broken every cycle.
	warn func(pricingfallback.Fallback)

	// queryTimeout bounds each Price List lookup (pricelist.FetchTimeout).
	queryTimeout time.Duration

	// failure is the last lookup that failed for a reason every other lookup
	// shares, whatever it looked up: a save's adoption asks nothing while it
	// is recent (liveStoragePrice).
	failure priceListFailure
}

// priceListFailure is when a Price List lookup last failed for a reason
// every other lookup shares (failureAnswer), and what it answers adoption;
// zero once a lookup has succeeded since.
type priceListFailure struct {
	mu     sync.Mutex
	at     time.Time
	answer liveAnswer
}

// failureAnswer is what a lookup that failed with err answers a save's
// adoption, by what the Price List said (pricelist.ClassifyFailure), and
// whether every other lookup would fail so too, which stops them
// (pm.failure):
//   - no answer (including expired or unrecognized credentials): liveLater,
//     as a later save may get one, and shared;
//   - a refusal (pricing:GetProducts denied): liveNone, for good, and shared;
//   - any other answer (a region or price it doesn't list, a request it
//     rejects): liveNone, for good, and that lookup's alone.
func failureAnswer(err error) (liveAnswer, bool) {
	switch pricelist.ClassifyFailure(err) {
	case pricelist.FailureNoAnswer:
		return liveLater, true
	case pricelist.FailureRefused:
		return liveNone, true
	default:
		return liveNone, false
	}
}

// note records a lookup that failed at, its failure's time, answering
// adoption answer.
func (f *priceListFailure) note(answer liveAnswer, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.at, f.answer = at, answer
}

// clear records a lookup that succeeded: the Price List answers again.
func (f *priceListFailure) clear() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.at, f.answer = time.Time{}, liveNone
}

// recent is what the last shared failure answered adoption, and whether it
// is recent at now: less than pricelist.FailureRetryAfter before it, as
// long as a failed lookup's price stays cached (cacheTTL).
func (f *priceListFailure) recent(now time.Time) (liveAnswer, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.at.IsZero() || now.Sub(f.at) >= pricelist.FailureRetryAfter {
		return liveNone, false
	}
	return f.answer, true
}

// fallBack caches price as key's, from the fallback table for f's reason, and
// says so. A failure every other lookup shares is noted (failure), unless
// ctx, the lookup's, had ended: a cancelled command isn't a Price List that
// fails.
func (pm *PricingManager) fallBack(ctx context.Context, cacheKey string, price float64, f pricingfallback.Fallback) {
	pm.logger.Debug("price from the fallback table", "class", f.Class, "component", f.Component, "reason", f.Reason, "error", f.Err)
	if f.Err != nil && ctx.Err() == nil {
		if answer, shared := failureAnswer(f.Err); shared {
			pm.failure.note(answer, time.Now())
		}
	}
	pm.warn(f)
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()
	pm.cache.data[cacheKey] = CachedPrice{
		Price:     price,
		Currency:  pm.config.Currency,
		Timestamp: time.Now(),
		Source:    "fallback",
		fallback:  &f,
	}
}

// apiOn reports whether pm reads live prices: the API is on and it has a
// client.
func (pm *PricingManager) apiOn() bool {
	return pm.config.UseAWSPricingAPI && pm.pricingAPI != nil
}

// PricingCache holds cached pricing data
type PricingCache struct {
	data       map[string]CachedPrice
	lastUpdate time.Time
	duration   time.Duration
	mu         sync.RWMutex
}

// CachedPrice represents a cached price entry
type CachedPrice struct {
	Price     float64   `json:"price"`
	Currency  string    `json:"currency"`
	Timestamp time.Time `json:"timestamp"`
	Source    string    `json:"source"` // "aws_api", "fallback"

	// fallback is why a "fallback" price came from the table.
	fallback *pricingfallback.Fallback
}

// CostEstimate represents a cost estimate for an operation.
//
// StorageCost and the monitoring fee are paid each month the data is kept,
// and RequestCost and DataTransferCost once, when it is uploaded (#2546):
// MonthlyCost and OneTimeCost. TotalCost is the first month's, the two
// together, which is what an upload records as its spend.
type CostEstimate struct {
	StorageCost      float64           `json:"storage_cost"`
	RequestCost      float64           `json:"request_cost"`
	DataTransferCost float64           `json:"data_transfer_cost"`
	TotalCost        float64           `json:"total_cost"`
	Currency         string            `json:"currency"`
	EstimatedAt      time.Time         `json:"estimated_at"`
	Discounts        DiscountBreakdown `json:"discounts"`
	Breakdown        CostBreakdown     `json:"breakdown"`

	// MonthlyCost is what the data costs each month it is kept: its storage
	// and INTELLIGENT_TIERING's monitoring fee.
	MonthlyCost float64 `json:"monthly_cost"`
	// OneTimeCost is what its upload costs, once: the requests and the data
	// transfer in.
	OneTimeCost float64 `json:"one_time_cost"`

	// PriceSources says where each price the estimate used came from (#1312,
	// #1391): component, then price, then aws_pricing_api, fallback_pricing or
	// custom_pricing.
	PriceSources pricingfallback.Sources `json:"price_sources,omitempty"`
	// FallbackVerifiedOn is the fallback table's verified_on date when any
	// price came from it.
	FallbackVerifiedOn string `json:"fallback_table_verified_on,omitempty"`
	// Fallbacks are the prices taken from the table, and why:
	// cost_control.require_live_pricing refuses to enforce a budget on them.
	Fallbacks []pricingfallback.Fallback `json:"-"`

	// StorageCost, RequestCost, DataTransferCost, TotalCost, MonthlyCost and
	// OneTimeCost are net of the user's contract pricing (#1391). Each
	// _list_net gives that figure at list prices and net, and the savings:
	// TotalCostListNet.NetCost is TotalCost, what is recorded. The budget
	// gate doesn't enforce TotalCost: it charges the storage to the end of
	// the budget's window, and RequestCostListNet once (NewUploadOf).
	StorageCostListNet      pricelist.Amount `json:"storage_cost_list_net"`
	RequestCostListNet      pricelist.Amount `json:"request_cost_list_net"`
	DataTransferCostListNet pricelist.Amount `json:"data_transfer_cost_list_net"`
	MonitoringCostListNet   pricelist.Amount `json:"monitoring_cost_list_net"`
	TotalCostListNet        pricelist.Amount `json:"total_cost_list_net"`
	MonthlyCostListNet      pricelist.Amount `json:"monthly_cost_list_net"`
	OneTimeCostListNet      pricelist.Amount `json:"one_time_cost_list_net"`
	// DiscountsApplied names the discounts and price overrides that changed a
	// price, in the order first applied.
	DiscountsApplied []string `json:"discounts_applied,omitempty"`

	// Objects is how many data objects the estimate prices the upload as
	// storing (#1528): the count given, or, with ObjectsAssumed,
	// AssumedObjects for the size. A direct upload stores one per file, a
	// chunked one one per chunk.
	Objects        int64 `json:"objects"`
	ObjectsAssumed bool  `json:"objects_assumed,omitempty"`

	// rates are the prices the storage was priced at, which the accrual entry
	// recorded with the estimate accrues at (#1472, P11).
	rates estimateRates
	// small is the small objects the storage was priced with, per object
	// (#2198), which the accrual entry recorded with the estimate keeps; nil
	// when priced on the average.
	small *pricingfallback.SmallObjects
}

// estimateRates are an estimate's storage prices: the class's, STANDARD's
// for the archive classes' 8 KB an object, and Intelligent-Tiering's
// monitoring fee, each at list and net, and where the class's came from.
type estimateRates struct {
	storage, standard, monitoring pricelist.Rate
	// source is RateLive, RateTable or RateCustom.
	source string
}

// AssumedObjectBytes is the object size EstimateArchivalCost assumes when it
// isn't told how many objects an upload stores: 100 MiB.
const AssumedObjectBytes = 100 << 20

// AssumedObjects is how many objects EstimateArchivalCost assumes sizeGB is
// stored as when the count isn't known: one per AssumedObjectBytes, at least
// one.
func AssumedObjects(sizeGB float64) int64 {
	return max(1, int64(math.Ceil(sizeGB*(1<<30)/AssumedObjectBytes)))
}

// usedPrice records, on e, where key's component price came from: the price
// cached under cacheKey, or the user's price override when r is one (#1391).
// A price overridden is not the table's, whatever its list price's source, so
// cost_control.require_live_pricing doesn't refuse it.
func (pm *PricingManager) usedPrice(e *CostEstimate, component pricingfallback.Component, key, cacheKey string, r pricelist.Rate) {
	pm.cache.mu.RLock()
	cached := pm.cache.data[cacheKey]
	pm.cache.mu.RUnlock()
	if e.PriceSources == nil {
		e.PriceSources = pricingfallback.Sources{}
	}
	e.applied(r)
	if r.Override {
		e.PriceSources.Set(component, key, pricingfallback.SourceCustom)
		return
	}
	e.PriceSources.Set(component, key, pricingSourceLabel(cached.Source))
	if cached.Source == "fallback" && cached.fallback != nil {
		e.Fallbacks = append(e.Fallbacks, *cached.fallback)
		e.FallbackVerifiedOn = pricingfallback.VerifiedOn
	}
}

// rateSource is where r, the price cached under cacheKey under the contract,
// came from, as an accrual rate names it: RateCustom for a price override,
// RateLive for the Price List's, RateTable otherwise.
func (pm *PricingManager) rateSource(cacheKey string, r pricelist.Rate) string {
	if r.Override {
		return RateCustom
	}
	pm.cache.mu.RLock()
	defer pm.cache.mu.RUnlock()
	if pm.cache.data[cacheKey].Source == "aws_api" {
		return RateLive
	}
	return RateTable
}

// applied adds the names of what changed r's price to e.DiscountsApplied.
func (e *CostEstimate) applied(r pricelist.Rate) {
	if r.Override || r.Net != r.List {
		e.DiscountsApplied = pricelist.MergeNames(e.DiscountsApplied, r.Applied...)
	}
}

// DiscountBreakdown is the estimate's total at list prices and net of the
// contract pricing (#1391): OriginalCost is the list cost, TotalDiscount the
// savings, DiscountedCost the net cost. The per-kind fields are always 0: the
// global, service, Reserved Instance, Savings Plans and enterprise discounts
// they reported were replaced by cost_control.pricing.discounts, and are kept
// so existing JSON readers don't break.
type DiscountBreakdown struct {
	GlobalDiscount       float64 `json:"global_discount"`
	ServiceDiscount      float64 `json:"service_discount"`
	VolumeDiscount       float64 `json:"volume_discount"`
	ReservedDiscount     float64 `json:"reserved_discount"`
	SavingsPlansDiscount float64 `json:"savings_plans_discount"`
	EnterpriseDiscount   float64 `json:"enterprise_discount"`
	TotalDiscount        float64 `json:"total_discount"`
	OriginalCost         float64 `json:"original_cost"`
	DiscountedCost       float64 `json:"discounted_cost"`
}

// CostBreakdown provides detailed cost breakdown
type CostBreakdown struct {
	StorageBreakdown  map[string]float64 `json:"storage_breakdown"`
	RequestBreakdown  map[string]float64 `json:"request_breakdown"`
	TransferBreakdown map[string]float64 `json:"transfer_breakdown"`
	ServiceBreakdown  map[string]float64 `json:"service_breakdown"`
	RegionBreakdown   map[string]float64 `json:"region_breakdown"`
}

// NewPricingManager creates a new pricing manager
func NewPricingManager(cfg *config.PricingConfig, awsCfg aws.Config, logger *slog.Logger) (*PricingManager, error) {
	if cfg == nil {
		return nil, fmt.Errorf("pricing config cannot be nil")
	}

	if logger == nil {
		logger = slog.Default()
	}

	cacheDuration, err := time.ParseDuration(cfg.PricingCacheDuration)
	if err != nil {
		cacheDuration = 24 * time.Hour // Default to 24 hours
		logger.Warn("Invalid pricing cache duration, using default", "duration", "24h", "error", err)
	}

	pm := &PricingManager{
		config:       cfg,
		contract:     pricelist.NewContract(cfg),
		warn:         pricingfallback.Warn,
		queryTimeout: pricelist.FetchTimeout,
		logger:       logger.With("component", "pricing-manager"),
		cache: &PricingCache{
			data:     make(map[string]CachedPrice),
			duration: cacheDuration,
		},
	}

	// Initialize AWS Pricing API client if enabled
	if cfg.UseAWSPricingAPI {
		// AWS Pricing API is only available in us-east-1
		pricingConfig := awsCfg.Copy()
		pricingConfig.Region = "us-east-1"
		pm.pricingAPI = pricing.NewFromConfig(pricingConfig)
	}

	return pm, nil
}

// EstimateArchivalCost estimates the cost for archiving sizeGB in storageClass
// as objects data objects. The budget gate checks it before an upload, and it
// is the cost recorded after one. objects 0 means the count isn't known, and
// the estimate assumes AssumedObjects. A direct-mode upload stores one object
// per file, so many small files are many objects, each billed at the class's
// minimum size and each a PUT (#1294).
//
// sizeGB is priced as the bytes S3 stores. The recorded cost passes the
// upload's stored size when it was measured (ClassUsage.StoredBytes, #1702),
// and its raw size otherwise; the gate, which runs before anything is
// compressed, passes the raw size.
//
// Each object is billed as S3 bills it (pricingfallback.BilledStorageGB): at
// least the class's minimum size, and GLACIER's and DEEP_ARCHIVE's 40 KB on
// every object, 32 KB at the class's price and 8 KB at STANDARD's. The
// objects' sizes aren't given, so the minimum is applied to their average,
// which errs low on a mix of small and large ones, and INTELLIGENT_TIERING's
// fee is charged on as many as their bytes can hold at 128 KB each, which
// errs high (#2198). Its
// requests are those CargoShip sends it with (pricingfallback.RequestsToUpload):
// one PutObject, or a multipart upload of 64 MiB parts (#1528).
func (pm *PricingManager) EstimateArchivalCost(ctx context.Context, sizeGB float64, objects int64, storageClass config.StorageClass, region string) (*CostEstimate, error) {
	return pm.estimateArchival(ctx, sizeGB, objects, nil, storageClass, region)
}

// estimateArchival is EstimateArchivalCost of objects whose small objects,
// those under 128 KB, are small (#2198): each object is billed at the
// class's minimum, and INTELLIGENT_TIERING's fee charged on each of 128 KB
// or more. small nil is not known: the minimum is then applied to the
// average object size, which errs low on a mix of sizes, and the fee charged
// on as many objects as the bytes can hold (pricingfallback.MonitoredAtMost),
// which errs high. Small objects with an assumed object count aren't known.
func (pm *PricingManager) estimateArchival(ctx context.Context, sizeGB float64, objects int64, small *pricingfallback.SmallObjects,
	storageClass config.StorageClass, region string) (*CostEstimate, error) {
	// #2881: -100 GB was priced at -$2.30 a month, and NaN and Inf as NaN and
	// Inf, which a budget gate would compare and a record add up. Zero is
	// an empty upload's size, and is priced.
	if sizeGB < 0 || math.IsNaN(sizeGB) || math.IsInf(sizeGB, 0) {
		return nil, fmt.Errorf("size %v GB can't be priced: give a size of 0 or more", sizeGB)
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	estimate := &CostEstimate{
		Currency:    pm.config.Currency,
		EstimatedAt: time.Now(),
		Breakdown: CostBreakdown{
			StorageBreakdown:  make(map[string]float64),
			RequestBreakdown:  make(map[string]float64),
			TransferBreakdown: make(map[string]float64),
			ServiceBreakdown:  make(map[string]float64),
			RegionBreakdown:   make(map[string]float64),
		},
	}

	// Calculate storage cost
	storagePrice, err := pm.getStoragePrice(ctx, storageClass, region)
	if err != nil {
		return nil, fmt.Errorf("failed to get storage price: %w", err)
	}

	// The objects stored: as given, else AssumedObjects. INTELLIGENT_TIERING
	// charges a monitoring fee per object of 128 KB or more (#1291); the
	// minimum sizes and the fee came in only in the comparison estimates
	// (#1276), and this estimate is what the budget gate checks and what is
	// recorded after an upload.
	if objects <= 0 {
		objects = AssumedObjects(sizeGB)
		estimate.ObjectsAssumed = true
		small = nil
	}
	estimate.Objects = objects
	stored := int(objects)
	avgObjectBytes := sizeGB * (1 << 30) / float64(objects)
	avgObjectKB := avgObjectBytes / 1024

	// #1391: each price net of the contract pricing, with its list beside.
	// #1528: GLACIER's and DEEP_ARCHIVE's 8 KB an object is STANDARD storage,
	// at STANDARD's rate; a 40 KB minimum at the class's rate undercounted it.
	// #2198: each object at the minimum, and the fee on each of 128 KB or
	// more, where small says which they are.
	billed := pricingfallback.BilledStorageGB(storageClass, stored, sizeGB, avgObjectKB)
	bytes := int64(math.Round(sizeGB * (1 << 30)))
	monitored := pricingfallback.MonitoredAtMost(objects, bytes)
	if small != nil {
		s := *small
		estimate.small = &s
		billed, monitored = pricingfallback.BilledObjects(storageClass, objects, bytes, &s, objects, bytes)
	}
	storage := pm.contract.Rate(storageClass, pricingfallback.ComponentStorage, "", storagePrice)
	storageCost := storage.Cost(billed.ClassGB)
	pm.usedPrice(estimate, pricingfallback.ComponentStorage, string(storageClass), storageCacheKey(storageClass, region), storage)
	estimate.rates.storage, estimate.rates.source = storage, pm.rateSource(storageCacheKey(storageClass, region), storage)
	if billed.StandardGB > 0 {
		standardPrice, err := pm.getStoragePrice(ctx, config.StorageClassStandard, region)
		if err != nil {
			return nil, fmt.Errorf("failed to get STANDARD storage price for the archive overhead: %w", err)
		}
		standard := pm.contract.Rate(config.StorageClassStandard, pricingfallback.ComponentStorage, "", standardPrice)
		estimate.rates.standard = standard
		storageCost = storageCost.Plus(standard.Cost(billed.StandardGB))
		pm.usedPrice(estimate, pricingfallback.ComponentStorage, string(config.StorageClassStandard),
			storageCacheKey(config.StorageClassStandard, region), standard)
	}
	estimate.StorageCostListNet = storageCost
	estimate.StorageCost = storageCost.NetCost
	data := storage.Cost(sizeGB).NetCost
	estimate.Breakdown.StorageBreakdown[string(storageClass)] = data
	// The storage billed beyond the data's size: the minimum sizes, and the
	// archive classes' overhead. #2556: the data's cost is rounded as the
	// billed storage's is, by Rate.Cost. It was the size times the price,
	// whose multiplication arm64 fused into this subtraction, so where S3
	// bills only the size the penalty was the product's rounding, not 0.
	estimate.Breakdown.StorageBreakdown["minimum_size_penalty"] = storageCost.NetCost - data

	listMonitoring := pricingfallback.MonitoringCostOf(storageClass, monitored)
	monitoring := pm.contract.Rate(storageClass, pricingfallback.ComponentMonitoring, "", pricingfallback.IntelligentTieringMonitoringFee)
	estimate.rates.monitoring = monitoring
	estimate.MonitoringCostListNet = monitoring.Cost(listMonitoring / pricingfallback.IntelligentTieringMonitoringFee)
	estimate.Breakdown.ServiceBreakdown["monitoring"] = estimate.MonitoringCostListNet.NetCost
	if listMonitoring > 0 {
		// The fee is the table's: CargoShip doesn't read it from the Price List.
		f := pricingfallback.Fallback{Class: storageClass, Component: pricingfallback.ComponentMonitoring,
			Region: region, Reason: pricingfallback.ReasonNotRead}
		pm.warn(f)
		estimate.applied(monitoring)
		if monitoring.Override {
			estimate.PriceSources.Set(pricingfallback.ComponentMonitoring, string(storageClass), pricingfallback.SourceCustom)
		} else {
			estimate.PriceSources.Set(pricingfallback.ComponentMonitoring, string(storageClass), pricingfallback.SourceTable)
			estimate.Fallbacks = append(estimate.Fallbacks, f)
			estimate.FallbackVerifiedOn = pricingfallback.VerifiedOn
		}
	}

	// The requests CargoShip sends the objects with (#1528): one PutObject
	// each, or a multipart upload's Create, 64 MiB parts and Complete. It
	// counted one PUT per 100 MB. DEEP_ARCHIVE bills the Create and the parts
	// at a price of their own.
	reqs := pricingfallback.RequestsToUpload(storageClass, objects, avgObjectBytes)
	requestPrice, err := pm.getRequestPrice(ctx, "PUT", storageClass, region)
	if err != nil {
		return nil, fmt.Errorf("failed to get request price: %w", err)
	}
	put := pm.contract.Rate(storageClass, pricingfallback.ComponentRequests, "PUT", requestPrice)
	pm.usedPrice(estimate, pricingfallback.ComponentRequests, string(storageClass)+" PUT", requestCacheKey("PUT", storageClass, region), put)
	requestCost := put.Cost(reqs.Puts / 1000) // Pricing is per 1000 requests
	estimate.Breakdown.RequestBreakdown["PUT"] = requestCost.NetCost
	if reqs.Parts > 0 {
		partPrice, err := pm.getRequestPrice(ctx, pricingfallback.VerbPart, storageClass, region)
		if err != nil {
			return nil, fmt.Errorf("failed to get multipart part request price: %w", err)
		}
		part := pm.contract.Rate(storageClass, pricingfallback.ComponentRequests, pricingfallback.VerbPart, partPrice)
		pm.usedPrice(estimate, pricingfallback.ComponentRequests, string(storageClass)+" "+pricingfallback.VerbPart,
			requestCacheKey(pricingfallback.VerbPart, storageClass, region), part)
		partCost := part.Cost(reqs.Parts / 1000)
		estimate.Breakdown.RequestBreakdown[pricingfallback.VerbPart] = partCost.NetCost
		requestCost = requestCost.Plus(partCost)
	}
	estimate.RequestCostListNet = requestCost
	estimate.RequestCost = requestCost.NetCost

	// Calculate data transfer cost (assume upload from internet). Ingress is
	// free, so there is nothing for a contract to discount.
	transferPrice, err := pm.getDataTransferPrice(ctx, "upload", region)
	if err != nil {
		pm.logger.Warn("Failed to get data transfer price, assuming free", "error", err)
		transferPrice = 0 // Uploads are typically free
	}

	// Rounded (float64), as in Rate.Cost: arm64 fused the multiplication
	// into NewAmount's list less net, so the savings of a nonzero price
	// were the product's rounding (#2556).
	estimate.DataTransferCost = float64(sizeGB * transferPrice)
	estimate.DataTransferCostListNet = pricelist.NewAmount(estimate.DataTransferCost, estimate.DataTransferCost)
	estimate.Breakdown.TransferBreakdown["upload"] = estimate.DataTransferCost

	// The total, at list prices and net: budgets are enforced on net (#1391).
	estimate.TotalCostListNet = estimate.StorageCostListNet.Plus(estimate.RequestCostListNet).
		Plus(estimate.DataTransferCostListNet).Plus(estimate.MonitoringCostListNet)
	estimate.TotalCost = estimate.TotalCostListNet.NetCost
	// #2546: storage and monitoring each month, the upload once.
	estimate.MonthlyCostListNet = estimate.StorageCostListNet.Plus(estimate.MonitoringCostListNet)
	estimate.MonthlyCost = estimate.MonthlyCostListNet.NetCost
	estimate.OneTimeCostListNet = estimate.RequestCostListNet.Plus(estimate.DataTransferCostListNet)
	estimate.OneTimeCost = estimate.OneTimeCostListNet.NetCost
	estimate.Discounts = DiscountBreakdown{
		OriginalCost:   estimate.TotalCostListNet.ListCost,
		TotalDiscount:  estimate.TotalCostListNet.Savings,
		DiscountedCost: estimate.TotalCostListNet.NetCost,
	}
	estimate.Breakdown.ServiceBreakdown["s3"] = estimate.TotalCost
	estimate.Breakdown.RegionBreakdown[region] = estimate.TotalCost

	return estimate, nil
}

// getStoragePrice retrieves storage pricing for the specified storage class and region
func (pm *PricingManager) getStoragePrice(ctx context.Context, storageClass config.StorageClass, region string) (float64, error) {
	cacheKey := storageCacheKey(storageClass, region)

	// Check cache first
	if price, ok := pm.getCachedPrice(cacheKey); ok {
		return price.Price, nil
	}

	var price float64
	var err error

	// This is the list price. The user's price overrides apply on top of it
	// (#1391), so the savings against it can be shown.
	f := pricingfallback.Fallback{Class: storageClass, Component: pricingfallback.ComponentStorage, Region: region, Reason: pricingfallback.ReasonNotLive}
	if pm.apiOn() {
		price, err = pm.getAWSStoragePrice(ctx, storageClass, region)
		if err == nil {
			pm.setCachedPrice(cacheKey, price, "aws_api")
			return price, nil
		}
		f.Reason, f.Err = pricelist.FallbackReason(err), err
	}
	// Cache the fallback so a failing or unauthorized pricing API is not
	// re-called on every single lookup (#657).
	price = pm.getFallbackStoragePrice(storageClass)
	pm.fallBack(ctx, cacheKey, price, f)
	return price, nil
}

// liveStoragePrice is class's storage price in region from the AWS Price
// List, at list prices, asked under ctx, and what the Price List answered
// (liveAnswer): a save's adoption prices a legacy record's rate with it
// (#1472, liveLookup), as an upload's own entry is priced.
//   - livePriced: a price above 0 (a price of 0 would make an entry free,
//     erring low), from the cache when it holds one, whether or not ctx has
//     ended (the #1768 review, round 8).
//   - liveLater: the Price List didn't answer (a network failure, a timeout,
//     a throttled or failed request, credentials it didn't take), which a
//     later save may not meet, or ctx had ended, and nothing was asked.
//   - liveNone, for good: the API is off, the credentials are denied it, it
//     lists no price for the region and class, or it rejects the query
//     (failureAnswer).
//
// A failed lookup's price is cached (getStoragePrice), so a failing Price
// List isn't asked again for each record (#657, #1443), and once any lookup
// has failed for a reason every other one shares (pm.failure), whatever it
// looked up, nothing is asked until pricelist.FailureRetryAfter has passed
// since that failure, or a lookup has succeeded.
func (pm *PricingManager) liveStoragePrice(ctx context.Context, class config.StorageClass, region string) (float64, liveAnswer) {
	if !pm.apiOn() {
		return 0, liveNone
	}
	if cached, ok := pm.getCachedPrice(storageCacheKey(class, region)); ok && cached.Source == "aws_api" {
		if cached.Price > 0 {
			return cached.Price, livePriced
		}
		return 0, liveNone
	}
	if ctx.Err() != nil {
		return 0, liveLater // a save cut short asks nothing (liveLookup.at)
	}
	if answer, failing := pm.failure.recent(time.Now()); failing {
		return 0, answer
	}
	price, err := pm.getStoragePrice(ctx, class, region)
	if err != nil { // getStoragePrice falls back rather than fail; an error is no live price either
		return 0, liveNone
	}
	if pm.storagePriceSource(class, region) == "aws_api" {
		if price > 0 {
			return price, livePriced
		}
		return 0, liveNone
	}
	if f := pm.cachedFallback(storageCacheKey(class, region)); f != nil && f.Err != nil {
		answer, _ := failureAnswer(f.Err)
		return 0, answer
	}
	return 0, liveNone
}

// accrualPricer is the pricer adoption prices legacy records with, under
// pm's contract, from the table; a save's adoption adds liveStoragePrice
// (liveLookup).
func (pm *PricingManager) accrualPricer() accrualPricer {
	return accrualPricer{contract: pm.contract}
}

// storageCacheKey is getStoragePrice's cache key.
func storageCacheKey(storageClass config.StorageClass, region string) string {
	return fmt.Sprintf("storage_%s_%s", storageClass, region)
}

// requestCacheKey is getRequestPrice's cache key.
func requestCacheKey(requestType string, storageClass config.StorageClass, region string) string {
	return fmt.Sprintf("request_%s_%s_%s", requestType, storageClass, region)
}

// getRequestPrice retrieves request pricing
func (pm *PricingManager) getRequestPrice(ctx context.Context, requestType string, storageClass config.StorageClass, region string) (float64, error) {
	cacheKey := requestCacheKey(requestType, storageClass, region)

	// Check cache first
	if price, ok := pm.getCachedPrice(cacheKey); ok {
		return price.Price, nil
	}

	var price float64

	// The list price, as getStoragePrice's is: from the AWS Pricing API if
	// enabled, falling back to the static table on error.
	if strings.ToUpper(requestType) == "DELETE" {
		// Free in every class: the table's $0, with nothing to look up or warn of.
		pm.setCachedPrice(cacheKey, 0, "fallback")
		return 0, nil
	}
	f := pricingfallback.Fallback{Class: storageClass, Component: pricingfallback.ComponentRequests, Region: region, Reason: pricingfallback.ReasonNotLive}
	if pm.apiOn() {
		apiPrice, err := pm.getAWSRequestPrice(ctx, strings.ToUpper(requestType), storageClass, region)
		if err == nil {
			pm.setCachedPrice(cacheKey, apiPrice, "aws_api")
			return apiPrice, nil
		}
		f.Reason, f.Err = pricelist.FallbackReason(err), err
	}
	price = pm.getFallbackRequestPrice(requestType, storageClass)
	pm.fallBack(ctx, cacheKey, price, f)
	return price, nil
}

// getDataTransferPrice retrieves data transfer pricing
func (pm *PricingManager) getDataTransferPrice(ctx context.Context, transferType, region string) (float64, error) {
	cacheKey := transferCacheKey(transferType, region)

	// Check cache first
	if price, ok := pm.getCachedPrice(cacheKey); ok {
		return price.Price, nil
	}

	var price float64

	// The list price. Data transfer in is free. Out to the internet is priced live when the
	// API is on (#1391), else from the table.
	switch transferType {
	case "download":
		f := pricingfallback.Fallback{Component: pricingfallback.ComponentEgress, Region: region, Reason: pricingfallback.ReasonNotLive}
		if pm.apiOn() {
			live, err := pm.getAWSEgressPrice(ctx, region)
			if err == nil {
				pm.setCachedPrice(cacheKey, live, "aws_api")
				return live, nil
			}
			f.Reason, f.Err = pricelist.FallbackReason(err), err
		}
		price = pricingfallback.InternetEgressUSDPerGB
		pm.fallBack(ctx, cacheKey, price, f)
		return price, nil
	default:
		price = 0 // Uploads are free
	}

	pm.setCachedPrice(cacheKey, price, "fallback")
	return price, nil
}

// Helper methods for AWS Pricing API integration

// getAWSStoragePrice queries the AWS Price List API for the per-GB-month storage
// price of storageClass in region, through the one mapping both live-pricing
// paths share (pricing.StorageQuery): DEEP_ARCHIVE's under its own service code,
// AmazonS3GlacierDeepArchive, and never a staging charge (#1391). Returns an
// error (so the caller falls back to the static table) when the storage class
// has no Price List mapping or the query yields no usable price.
func (pm *PricingManager) getAWSStoragePrice(ctx context.Context, storageClass config.StorageClass, region string) (float64, error) {
	q, ok := pricelist.StorageQuery(storageClass)
	if !ok {
		return 0, fmt.Errorf("%w: no Price List storage product for storage class %q", pricelist.ErrNotListed, storageClass)
	}
	return pm.queryAWSPrice(ctx, region, q)
}

// getAWSRequestPrice queries the AWS Price List API for the per-request price of
// requestType against storageClass in region, returned as a price per 1,000
// requests to match the rest of the pricing code. Request pricing varies by
// storage class (archival classes cost more per PUT), so the class selects the
// request product (pricing.RequestQuery: #252, #1208, #1253, #1391). Returns an
// error (caller falls back) when the request type has no Price List mapping or
// the query yields no usable price.
func (pm *PricingManager) getAWSRequestPrice(ctx context.Context, requestType string, storageClass config.StorageClass, region string) (float64, error) {
	q, ok := pricelist.RequestQuery(requestType, storageClass)
	if !ok {
		return 0, fmt.Errorf("%w: no Price List request product for %s requests on %s", pricelist.ErrNotListed, requestType, storageClass)
	}
	// The API returns a per-request price; the rest of the code works in
	// price-per-1,000-requests, so scale up.
	perRequest, err := pm.queryAWSPrice(ctx, region, q)
	if err != nil {
		return 0, err
	}
	return perRequest * 1000, nil
}

// getAWSEgressPrice queries the AWS Price List API for S3's data transfer out
// to the internet from region, USD per GB: AWSDataTransfer's first tier
// (pricing.InternetEgressQuery, #1391).
func (pm *PricingManager) getAWSEgressPrice(ctx context.Context, region string) (float64, error) {
	return pm.queryAWSPrice(ctx, region, pricelist.InternetEgressQuery())
}

// Fallback pricing methods delegate to the canonical pricingfallback tables so
// the numbers are defined in exactly one place (#237).
func (pm *PricingManager) getFallbackStoragePrice(storageClass config.StorageClass) float64 {
	return pricingfallback.StoragePrice(storageClass)
}

// getFallbackRequestPrice returns the per-1000 request price for a verb and
// storage class. PUT/COPY/POST/LIST prices vary by storage class (archival
// classes cost far more per request than Standard); GET/SELECT and DELETE are
// verb-only. Previously this ignored storageClass and priced every PUT at the
// Standard rate, undercounting Glacier/Deep-Archive uploads (#237).
func (pm *PricingManager) getFallbackRequestPrice(requestType string, storageClass config.StorageClass) float64 {
	return pricingfallback.RequestPrice(requestType, storageClass)
}

// Cache management methods
func (pm *PricingManager) getCachedPrice(key string) (CachedPrice, bool) {
	pm.cache.mu.RLock()
	defer pm.cache.mu.RUnlock()

	price, exists := pm.cache.data[key]
	if !exists {
		return CachedPrice{}, false
	}

	// Check if cache entry is still valid
	if time.Since(price.Timestamp) > pm.cacheTTL(price) {
		return CachedPrice{}, false
	}

	return price, true
}

// cacheTTL is how long price stays cached: the cache duration (24 hours by
// default), but a table price taken after a live lookup failed only until the
// lookup is worth trying again (#1443). Cached for the whole duration, one
// network blip priced a long-lived agent from the table for a day, and with
// require_live_pricing refused every cycle for that day. The short TTL still
// spares a failing Price List a call per lookup (#657).
func (pm *PricingManager) cacheTTL(price CachedPrice) time.Duration {
	if price.fallback != nil && price.fallback.Err != nil {
		return min(pm.cache.duration, pricelist.FailureRetryAfter)
	}
	return pm.cache.duration
}

// setCachedPrice caches price as key's, from source. A live price ("aws_api")
// is a lookup that succeeded: the Price List answers again (failure).
func (pm *PricingManager) setCachedPrice(key string, price float64, source string) {
	if source == "aws_api" {
		pm.failure.clear()
	}
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()

	pm.cache.data[key] = CachedPrice{
		Price:     price,
		Currency:  pm.config.Currency,
		Timestamp: time.Now(),
		Source:    source,
	}
}

// storagePriceSource reports where the last getStoragePrice for these
// arguments got its price: "aws_api", "fallback" or "custom" ("" if none was
// looked up). The key is getStoragePrice's cache key.
func (pm *PricingManager) storagePriceSource(storageClass config.StorageClass, region string) string {
	return pm.cachedSource(storageCacheKey(storageClass, region))
}

// requestPriceSource is storagePriceSource for getRequestPrice.
func (pm *PricingManager) requestPriceSource(requestType string, storageClass config.StorageClass, region string) string {
	return pm.cachedSource(requestCacheKey(requestType, storageClass, region))
}

// cachedSource returns the Source of the price cached under key, expired or not.
func (pm *PricingManager) cachedSource(key string) string {
	pm.cache.mu.RLock()
	defer pm.cache.mu.RUnlock()
	return pm.cache.data[key].Source
}

// cachedFallback returns why the price cached under key is the fallback
// table's, expired or not, or nil when it isn't.
func (pm *PricingManager) cachedFallback(key string) *pricingfallback.Fallback {
	pm.cache.mu.RLock()
	defer pm.cache.mu.RUnlock()
	return pm.cache.data[key].fallback
}

// pricingSourceLabel maps a cached price's source to the label `cost pricing`
// reports.
func pricingSourceLabel(cached string) string {
	switch cached {
	case "aws_api":
		return "aws_pricing_api"
	case "custom":
		return "custom_pricing"
	default:
		return "fallback_pricing"
	}
}

// summarizePricingSources folds per-price labels into one: the shared label
// when they all agree, "mixed" when they don't.
func summarizePricingSources(sets ...map[string]string) string {
	label := ""
	for _, set := range sets {
		for _, l := range set {
			if label == "" {
				label = l
			} else if l != label {
				return "mixed"
			}
		}
	}
	if label == "" {
		return "fallback_pricing"
	}
	return label
}

// ClearCache clears the pricing cache
func (pm *PricingManager) ClearCache() {
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()

	pm.cache.data = make(map[string]CachedPrice)
	pm.logger.Info("Pricing cache cleared")
}

// GetCacheStats returns cache statistics
func (pm *PricingManager) GetCacheStats() map[string]interface{} {
	pm.cache.mu.RLock()
	defer pm.cache.mu.RUnlock()

	stats := make(map[string]interface{})
	stats["total_entries"] = len(pm.cache.data)
	stats["cache_duration"] = pm.cache.duration.String()
	stats["last_update"] = pm.cache.lastUpdate

	sourceCounts := make(map[string]int)
	for _, entry := range pm.cache.data {
		sourceCounts[entry.Source]++
	}
	stats["sources"] = sourceCounts

	return stats
}

// ComparisonEstimate represents naive vs CargoShip chunking cost comparison
// Issue #169: Show chunking benefits in cost estimates
type ComparisonEstimate struct {
	NaiveUploadCost   *CostEstimate    `json:"naive_upload_cost"`
	ChunkedUploadCost *CostEstimate    `json:"chunked_upload_cost"`
	SavingsBreakdown  SavingsBreakdown `json:"savings_breakdown"`
	Recommendations   []string         `json:"recommendations"`
	FileStats         FileStatistics   `json:"file_stats"`
	// PerObjectBounded says each side's per-object charges are bounds
	// (#2469): the objects' sizes aren't given, so the 128 KB minimum and
	// INTELLIGENT_TIERING's monitoring fee are the least S3 can bill the
	// files and the most it can bill the chunks, and the savings the least
	// the chunks can save. EstimateWithComparison always sets it.
	PerObjectBounded bool `json:"per_object_bounded,omitempty"`
}

// SavingsBreakdown shows cost savings from chunking. As the costs
// package's (#2522), a month's savings are the recurring ones, and the
// upload's requests, paid once, are saved once, in the first year.
type SavingsBreakdown struct {
	MinimumSizePenaltySaved float64 `json:"minimum_size_penalty_saved"`
	// RequestCostSaved is the one-time saving on the upload's requests.
	RequestCostSaved    float64 `json:"request_cost_saved"`
	MonitoringCostSaved float64 `json:"monitoring_cost_saved"`
	// TotalMonthlySavings is the saving each month, with no upload in it.
	TotalMonthlySavings float64 `json:"total_monthly_savings"`
	// SavingsPercentage is AnnualSavings as a percentage of the naive
	// layout's first-year cost.
	SavingsPercentage float64 `json:"savings_percentage"`
	// AnnualSavings is the first year's saving: 12 months of
	// TotalMonthlySavings and RequestCostSaved once.
	AnnualSavings float64 `json:"annual_savings"`
}

// FileStatistics provides file count and size information
type FileStatistics struct {
	TotalFiles        int     `json:"total_files"`
	TotalSizeGB       float64 `json:"total_size_gb"`
	AverageFileSizeKB float64 `json:"average_file_size_kb"`
	EstimatedChunks   int     `json:"estimated_chunks"`
}

// EstimateWithComparison calculates naive vs chunking cost comparison
// Issue #169: Show chunking benefits in cost estimates. The objects' sizes
// aren't given, so each per-object charge is a bound (#2469): the files are
// billed the least S3 can bill them (pricingfallback.BilledObjectsAtLeast)
// and the chunks the most (BilledObjectsAtMost), so the comparison never
// claims more savings than S3 would give. They were billed by each side's
// average size, which errs either way on a mix of sizes.
func (pm *PricingManager) EstimateWithComparison(
	ctx context.Context,
	fileCount int,
	totalSizeGB float64,
	storageClass config.StorageClass,
	region string,
	chunkCount int,
) (*ComparisonEstimate, error) {
	// Calculate file statistics
	avgFileSizeKB := (totalSizeGB * 1024 * 1024) / float64(fileCount)

	fileStats := FileStatistics{
		TotalFiles:        fileCount,
		TotalSizeGB:       totalSizeGB,
		AverageFileSizeKB: avgFileSizeKB,
		EstimatedChunks:   chunkCount,
	}

	bytes := int64(math.Round(totalSizeGB * (1 << 30)))
	naiveBill, naiveMonitored := pricingfallback.BilledObjectsAtLeast(storageClass, int64(max(fileCount, 0)), bytes)
	chunkBill, chunkMonitored := pricingfallback.BilledObjectsAtMost(storageClass, int64(max(chunkCount, 0)), bytes)

	// Calculate naive upload cost (individual files without chunking)
	naiveCost, err := pm.estimateNaiveUploadCost(ctx, fileCount, totalSizeGB, storageClass, region, avgFileSizeKB,
		naiveBill, naiveMonitored)
	if err != nil {
		return nil, fmt.Errorf("failed to estimate naive upload cost: %w", err)
	}

	// Calculate chunked upload cost (with CargoShip chunking)
	chunkedCost, err := pm.estimateChunkedUploadCost(ctx, chunkCount, totalSizeGB, storageClass, region,
		chunkBill, chunkMonitored)
	if err != nil {
		return nil, fmt.Errorf("failed to estimate chunked upload cost: %w", err)
	}

	// Calculate savings breakdown. #2522: TotalCost is a month's cost with
	// the upload's requests in it, which are paid once, and the annual
	// savings were 12 of its savings, the upload saved 12 times. A month
	// saves the rest; the first year saves 12 months and the upload once.
	naiveMonthly, chunkedMonthly := naiveCost.TotalCost-naiveCost.RequestCost, chunkedCost.TotalCost-chunkedCost.RequestCost
	savings := SavingsBreakdown{
		MinimumSizePenaltySaved: naiveCost.Breakdown.StorageBreakdown["minimum_size_penalty"],
		RequestCostSaved:        naiveCost.RequestCost - chunkedCost.RequestCost,
		MonitoringCostSaved:     naiveCost.Breakdown.ServiceBreakdown["monitoring"] - chunkedCost.Breakdown.ServiceBreakdown["monitoring"],
		TotalMonthlySavings:     naiveMonthly - chunkedMonthly,
	}

	savings.AnnualSavings = 12*savings.TotalMonthlySavings + savings.RequestCostSaved
	if naiveFirstYear := 12*naiveMonthly + naiveCost.RequestCost; naiveFirstYear > 0 {
		savings.SavingsPercentage = (savings.AnnualSavings / naiveFirstYear) * 100
	}

	// Generate recommendations
	recommendations := pm.generateRecommendations(fileStats, storageClass, savings)

	comparison := &ComparisonEstimate{
		NaiveUploadCost:   naiveCost,
		ChunkedUploadCost: chunkedCost,
		SavingsBreakdown:  savings,
		Recommendations:   recommendations,
		FileStats:         fileStats,
		PerObjectBounded:  true,
	}

	return comparison, nil
}

// estimateNaiveUploadCost calculates cost for uploading individual files
// without chunking: billed, the storage S3 bills them, and monitored of them
// monitored by INTELLIGENT_TIERING (#2469).
func (pm *PricingManager) estimateNaiveUploadCost(
	ctx context.Context,
	fileCount int,
	totalSizeGB float64,
	storageClass config.StorageClass,
	region string,
	avgFileSizeKB float64,
	billed pricingfallback.BilledStorage,
	monitored int64,
) (*CostEstimate, error) {
	estimate := &CostEstimate{
		Currency:    pm.config.Currency,
		EstimatedAt: time.Now(),
		Breakdown: CostBreakdown{
			StorageBreakdown:  make(map[string]float64),
			RequestBreakdown:  make(map[string]float64),
			TransferBreakdown: make(map[string]float64),
			ServiceBreakdown:  make(map[string]float64),
			RegionBreakdown:   make(map[string]float64),
		},
	}

	// Storage as S3 bills one object a file: the class's minimum size, and
	// GLACIER's and DEEP_ARCHIVE's overhead on every object (#1528).
	if err := pm.listStorage(ctx, estimate, storageClass, region, totalSizeGB, billed); err != nil {
		return nil, err
	}

	// The requests that store each file (#1528).
	reqs := pricingfallback.RequestsToUpload(storageClass, int64(fileCount), avgFileSizeKB*1024)
	if err := pm.listRequests(ctx, estimate, storageClass, region, reqs); err != nil {
		return nil, err
	}

	// INTELLIGENT_TIERING monitoring fee, for objects of at least 128 KB (#1276).
	monitoringCost := pricingfallback.MonitoringCostOf(storageClass, monitored)
	estimate.Breakdown.ServiceBreakdown["monitoring"] = monitoringCost

	// Data transfer (uploads are free)
	estimate.DataTransferCost = 0
	estimate.Breakdown.TransferBreakdown["upload"] = 0

	// The total includes the monitoring fee: it was added, then overwritten by
	// this sum, so the breakdown and the total disagreed (#1276).
	estimate.TotalCost = estimate.StorageCost + estimate.RequestCost + estimate.DataTransferCost + monitoringCost
	estimate.MonthlyCost, estimate.OneTimeCost = estimate.StorageCost+monitoringCost, estimate.RequestCost+estimate.DataTransferCost // #2546

	return estimate, nil
}

// estimateChunkedUploadCost calculates cost for uploading with CargoShip
// chunking: billed, the storage S3 bills the chunks, and monitored of them
// monitored by INTELLIGENT_TIERING (#2469).
func (pm *PricingManager) estimateChunkedUploadCost(
	ctx context.Context,
	chunkCount int,
	totalSizeGB float64,
	storageClass config.StorageClass,
	region string,
	billed pricingfallback.BilledStorage,
	monitored int64,
) (*CostEstimate, error) {
	estimate := &CostEstimate{
		Currency:    pm.config.Currency,
		EstimatedAt: time.Now(),
		Breakdown: CostBreakdown{
			StorageBreakdown:  make(map[string]float64),
			RequestBreakdown:  make(map[string]float64),
			TransferBreakdown: make(map[string]float64),
			ServiceBreakdown:  make(map[string]float64),
			RegionBreakdown:   make(map[string]float64),
		},
	}

	// Storage as S3 bills the chunks: large chunks pay no minimum size, but
	// each GLACIER or DEEP_ARCHIVE chunk carries the 40 KB overhead (#1528).
	avgChunkKB := 0.0
	if chunkCount > 0 {
		avgChunkKB = totalSizeGB * 1024 * 1024 / float64(chunkCount)
	}
	if err := pm.listStorage(ctx, estimate, storageClass, region, totalSizeGB, billed); err != nil {
		return nil, err
	}

	// The requests that send each chunk, multipart in 64 MiB parts (#1528).
	reqs := pricingfallback.RequestsToUpload(storageClass, int64(chunkCount), avgChunkKB*1024)
	if err := pm.listRequests(ctx, estimate, storageClass, region, reqs); err != nil {
		return nil, err
	}

	// INTELLIGENT_TIERING monitoring fee, per chunk rather than per file, for
	// chunks of at least 128 KB (#1276).
	monitoringCost := pricingfallback.MonitoringCostOf(storageClass, monitored)
	estimate.Breakdown.ServiceBreakdown["monitoring"] = monitoringCost

	// Data transfer (uploads are free)
	estimate.DataTransferCost = 0
	estimate.Breakdown.TransferBreakdown["upload"] = 0

	// The total includes the monitoring fee (#1276).
	estimate.TotalCost = estimate.StorageCost + estimate.RequestCost + estimate.DataTransferCost + monitoringCost
	estimate.MonthlyCost, estimate.OneTimeCost = estimate.StorageCost+monitoringCost, estimate.RequestCost+estimate.DataTransferCost // #2546

	return estimate, nil
}

// listStorage sets e's storage cost, at list prices, for a month of billed,
// the storage S3 bills objects totalling sizeGB in storageClass (#1528,
// #2469): the class's rate for the billed size, STANDARD's for GLACIER's and
// DEEP_ARCHIVE's 8 KB an object. minimum_size_penalty is the storage billed
// beyond the data's size.
func (pm *PricingManager) listStorage(ctx context.Context, e *CostEstimate, storageClass config.StorageClass, region string,
	sizeGB float64, billed pricingfallback.BilledStorage) error {
	price, err := pm.getStoragePrice(ctx, storageClass, region)
	if err != nil {
		return fmt.Errorf("failed to get storage price: %w", err)
	}
	e.StorageCost = billed.ClassGB * price
	if billed.StandardGB > 0 {
		standard, err := pm.getStoragePrice(ctx, config.StorageClassStandard, region)
		if err != nil {
			return fmt.Errorf("failed to get STANDARD storage price for the archive overhead: %w", err)
		}
		e.StorageCost += billed.StandardGB * standard
	}
	data := float64(sizeGB * price) // rounded, as in estimateArchival (#2556)
	e.Breakdown.StorageBreakdown[string(storageClass)] = data
	e.Breakdown.StorageBreakdown["minimum_size_penalty"] = e.StorageCost - data
	return nil
}

// listRequests sets e's request cost, at list prices, for reqs: the PUTs at
// the class's PUT price, and DEEP_ARCHIVE's multipart parts at its part
// price (#1528).
func (pm *PricingManager) listRequests(ctx context.Context, e *CostEstimate, storageClass config.StorageClass, region string,
	reqs pricingfallback.UploadRequests) error {
	put, err := pm.getRequestPrice(ctx, "PUT", storageClass, region)
	if err != nil {
		return fmt.Errorf("failed to get request price: %w", err)
	}
	e.RequestCost = reqs.Puts / 1000 * put
	e.Breakdown.RequestBreakdown["PUT"] = e.RequestCost
	if reqs.Parts > 0 {
		part, err := pm.getRequestPrice(ctx, pricingfallback.VerbPart, storageClass, region)
		if err != nil {
			return fmt.Errorf("failed to get multipart part request price: %w", err)
		}
		e.Breakdown.RequestBreakdown[pricingfallback.VerbPart] = reqs.Parts / 1000 * part
		e.RequestCost += reqs.Parts / 1000 * part
	}
	return nil
}

// calculateChargedSize calculates actual charged size considering the class's
// minimum billable object size, from the canonical table (#1276). It models
// GLACIER's and DEEP_ARCHIVE's overhead as a minimum; listStorage bills it as
// S3 does.
func (pm *PricingManager) calculateChargedSize(fileCount int, totalSizeGB float64, storageClass config.StorageClass, avgFileSizeKB float64) float64 {
	return pricingfallback.ChargedSizeGB(storageClass, fileCount, totalSizeGB, avgFileSizeKB)
}

// over says x, a figure worked in floating point, is over threshold by more
// than its last bits: a billionth of threshold, but never more than a
// millionth. The first year's cost and saving are each 12 months and the
// upload, and Go may fuse the multiplication into the sum, so a saving of
// exactly 75% of the cost read 75.000000000000014% (#2576), as the costs
// package's did (#2556).
func over(x, threshold float64) bool {
	return x-threshold > math.Min(1e-9*math.Max(1, math.Abs(threshold)), 1e-6)
}

// generateRecommendations generates cost optimization recommendations
func (pm *PricingManager) generateRecommendations(stats FileStatistics, storageClass config.StorageClass, savings SavingsBreakdown) []string {
	var recommendations []string

	// Savings percentage recommendations, of the first year's cost (#2522),
	// for over the share by more than its last bits (#2576).
	if over(savings.SavingsPercentage, 75) {
		recommendations = append(recommendations, "🎉 Excellent! CargoShip chunking saves >75% of this workload's first-year cost")
	} else if over(savings.SavingsPercentage, 50) {
		recommendations = append(recommendations, "✅ Great! CargoShip chunking saves >50% of this workload's first-year cost")
	} else if over(savings.SavingsPercentage, 25) {
		recommendations = append(recommendations, "👍 Good! CargoShip chunking saves >25% of this workload's first-year cost")
	}

	// #2537: these were the costs package's lines before #2503, each
	// written in of its figures: "eliminates 4x minimum size penalty on
	// archive tiers" of small files in any class, and "reduces PUT
	// requests by 99%" and "reduces monitoring fees by 99.9%" whatever
	// chunking saved. Each appears only when chunking saves what it names,
	// and names no figure the comparison doesn't give.
	if minimum := pricingfallback.MinBillableObjectBytes(storageClass); minimum > 0 &&
		stats.AverageFileSizeKB*1024 < pricingfallback.SmallObjectBytes && savings.MinimumSizePenaltySaved > 0 {
		how := fmt.Sprintf("bills each object at least %d KB; chunking stores fewer objects", minimum/1024)
		if minimum != pricingfallback.SmallObjectBytes {
			how = fmt.Sprintf("adds %d KB to each object it stores; chunking adds it to fewer", minimum/1024)
		}
		recommendations = append(recommendations, fmt.Sprintf("💡 Small files (under %d KB average) - %s %s",
			pricingfallback.SmallObjectBytes/1024, storageClass, how))
	}

	// Request cost recommendations
	if stats.TotalFiles > 10000 && savings.RequestCostSaved > 0 {
		recommendations = append(recommendations, "💡 High file count - chunking needs fewer PUT requests, saving on request costs")
	}

	// INTELLIGENT_TIERING recommendations
	if storageClass == config.StorageClassIntelligentTiering && stats.TotalFiles > 100000 && savings.MonitoringCostSaved > 0 {
		recommendations = append(recommendations, "💡 INTELLIGENT_TIERING with 100k+ files - chunking saves on monitoring fees")
	}

	// #2544's review, P3: a "First-year savings: $X" line gave the least
	// the chunks save, EstimateWithComparison being always a bound, as if
	// it were what they save. No command shows these lines, so it went
	// rather than be fixed; the costs package's says "at least".

	return recommendations
}
