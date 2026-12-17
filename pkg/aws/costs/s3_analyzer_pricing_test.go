package costs

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"testing"

	awspricing "github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// #1397: analyze prices every AWS cost through the calculator, as estimate
// does: storage, requests and the monitoring fee, live first, the canonical
// table second (saying so), net of the contract pricing. Requests and the
// monitoring fee came from flat provider rates: one GET and one LIST price for
// every class, no contract, no warning.

// tier is one storage class's objects in a bucket.
type tier struct {
	class   types.ObjectStorageClass
	objects int64
	bytes   int64
}

// bucketOf is the scan of a bucket holding tiers, each of objects of one
// size, which a scan counts as under 128 KB or not (#2469).
func bucketOf(tiers ...tier) *s3.BucketStats {
	st := &s3.BucketStats{
		StorageClassCounts:      map[types.ObjectStorageClass]int64{},
		StorageClassSizes:       map[types.ObjectStorageClass]int64{},
		StorageClassSmallCounts: map[types.ObjectStorageClass]int64{},
		StorageClassSmallSizes:  map[types.ObjectStorageClass]int64{},
	}
	for _, t := range tiers {
		st.StorageClassCounts[t.class] += t.objects
		st.StorageClassSizes[t.class] += t.bytes
		if t.objects > 0 && t.bytes < t.objects*pricingfallback.SmallObjectBytes {
			st.StorageClassSmallCounts[t.class] += t.objects
			st.StorageClassSmallSizes[t.class] += t.bytes
		}
		st.ObjectCount += t.objects
		st.TotalSize += t.bytes
	}
	if st.ObjectCount > 0 {
		st.AverageSize = float64(st.TotalSize) / float64(st.ObjectCount)
	}
	return st
}

const (
	kib = int64(1024)
	gib = 1024 * 1024 * kib
)

func awsAnalyzer(c *Calculator) *S3Analyzer { return NewS3Analyzer(c, nil, "us-east-1") }

func closeTo(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(b)) }

// TestS3Analyzer_RequestsPricedPerClass: a month's GETs (10% of the objects)
// are priced at each class's GET rate, and its LISTs (1%) at STANDARD's
// PUT-tier rate, which S3 bills a LIST at whatever the objects' class. The
// flat $0.0004 GET priced STANDARD_IA reads 2.5x too low.
func TestS3Analyzer_RequestsPricedPerClass(t *testing.T) {
	stats := bucketOf(tier{types.ObjectStorageClassStandardIa, 1_000_000, 1_000_000 * 256 * kib})
	got, err := awsAnalyzer(NewOfflineCalculator("us-east-1")).calculateCurrentCosts(context.Background(), stats)
	if err != nil {
		t.Fatal(err)
	}
	// 100,000 GETs at $0.001 per 1,000, 10,000 LISTs at $0.005.
	want := 100*pricingfallback.GetRequestPrice(config.StorageClassStandardIA) + 10*pricingfallback.PutRequestPrice(config.StorageClassStandard)
	if !closeTo(got.RequestCosts, want) {
		t.Errorf("request costs $%v, want $%v: STANDARD_IA GETs at $0.001 per 1,000, LISTs at STANDARD's $0.005", got.RequestCosts, want)
	}
}

// TestS3Analyzer_GlacierIRIsPricedAsGlacierIR: GLACIER_IR objects are priced
// as GLACIER_IR ($0.004, a 128 KB minimum), not as GLACIER ($0.0036, 40 KB).
func TestS3Analyzer_GlacierIRIsPricedAsGlacierIR(t *testing.T) {
	stats := bucketOf(tier{types.ObjectStorageClassGlacierIr, 1000, 1000 * 64 * kib})
	got, err := awsAnalyzer(NewOfflineCalculator("us-east-1")).calculateCurrentCosts(context.Background(), stats)
	if err != nil {
		t.Fatal(err)
	}
	// 1,000 objects billed at 128 KB each.
	want := 1000 * 128.0 / (1024 * 1024) * pricingfallback.StoragePrice(config.StorageClassGlacierIR)
	if !closeTo(got.StorageCost, want) {
		t.Errorf("GLACIER_IR storage $%v, want $%v (1,000 objects at the 128 KB minimum, $0.004 per GB-month)", got.StorageCost, want)
	}
}

// TestS3Analyzer_MonitoringFeeOnlyForMonitoredObjects: INTELLIGENT_TIERING
// charges its monitoring fee only for objects of 128 KB or more (#1276).
func TestS3Analyzer_MonitoringFeeOnlyForMonitoredObjects(t *testing.T) {
	a := awsAnalyzer(NewOfflineCalculator("us-east-1"))
	small, err := a.calculateCurrentCosts(context.Background(), bucketOf(tier{types.ObjectStorageClassIntelligentTiering, 1_000_000, 1_000_000 * 64 * kib}))
	if err != nil {
		t.Fatal(err)
	}
	if small.MonitoringFees != 0 {
		t.Errorf("1M objects of 64 KB: monitoring $%v, want $0 (objects under 128 KB aren't monitored)", small.MonitoringFees)
	}
	large, err := a.calculateCurrentCosts(context.Background(), bucketOf(tier{types.ObjectStorageClassIntelligentTiering, 1_000_000, 1_000_000 * 1024 * kib}))
	if err != nil {
		t.Fatal(err)
	}
	if want := 1000 * pricingfallback.IntelligentTieringMonitoringFee; !closeTo(large.MonitoringFees, want) {
		t.Errorf("1M objects of 1 MB: monitoring $%v, want $%v", large.MonitoringFees, want)
	}
}

// TestS3Analyzer_MigrationPricedPerClass: migrating reads each object at its
// class's GET rate and writes each chunk at its class's PUT rate.
func TestS3Analyzer_MigrationPricedPerClass(t *testing.T) {
	stats := bucketOf(tier{types.ObjectStorageClassDeepArchive, 100_000, 100 * gib})
	got := awsAnalyzer(NewOfflineCalculator("us-east-1")).estimateMigrationCost(context.Background(), stats, 10_000)
	if want := 10 * pricingfallback.PutRequestPrice(config.StorageClassDeepArchive); !closeTo(got.PutRequestCost, want) {
		t.Errorf("10,000 DEEP_ARCHIVE chunk PUTs $%v, want $%v at $0.05 per 1,000", got.PutRequestCost, want)
	}
	if want := 100 * pricingfallback.GetRequestPrice(config.StorageClassDeepArchive); !closeTo(got.GetRequestCost, want) {
		t.Errorf("100,000 DEEP_ARCHIVE GETs $%v, want $%v", got.GetRequestCost, want)
	}
}

// edp10 is a 10% discount on every AWS price.
func edp10() *pricing.Contract {
	return pricing.NewContract(&config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 10}}})
}

// mixedBucket holds every part of the bill analyze prices: small STANDARD_IA
// objects (the 128 KB minimum), monitored INTELLIGENT_TIERING ones, and
// DEEP_ARCHIVE.
func mixedBucket() *s3.BucketStats {
	return bucketOf(
		tier{types.ObjectStorageClassStandard, 200_000, 20 * gib},
		tier{types.ObjectStorageClassStandardIa, 500_000, 500_000 * 40 * kib},
		tier{types.ObjectStorageClassIntelligentTiering, 400_000, 400 * gib},
		tier{types.ObjectStorageClassDeepArchive, 50_000, 500 * gib},
	)
}

// TestS3Analyzer_ContractAppliesToEveryAWSPrice: with a 10% discount on
// everything, every AWS figure, requests and monitoring included, is 90% of
// its list price. Storage alone was net, so the total was half-net.
func TestS3Analyzer_ContractAppliesToEveryAWSPrice(t *testing.T) {
	ctx := context.Background()
	stats := mixedBucket()
	list, err := awsAnalyzer(NewOfflineCalculator("us-east-1")).calculateCurrentCosts(ctx, stats)
	if err != nil {
		t.Fatal(err)
	}
	net, err := awsAnalyzer(NewOfflineCalculator("us-east-1").WithContract(edp10())).calculateCurrentCosts(ctx, stats)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		list, net float64
	}{
		{"storage", list.StorageCost, net.StorageCost},
		{"monitoring", list.MonitoringFees, net.MonitoringFees},
		{"requests", list.RequestCosts, net.RequestCosts},
		{"total", list.TotalMonthlyCost, net.TotalMonthlyCost},
	} {
		if c.list == 0 {
			t.Errorf("%s: list $0; the bucket should exercise it", c.name)
		}
		if !closeTo(c.net, 0.9*c.list) {
			t.Errorf("%s: net $%v, want 90%% of list $%v", c.name, c.net, c.list)
		}
	}

	ml := awsAnalyzer(NewOfflineCalculator("us-east-1")).estimateMigrationCost(ctx, stats, 1000)
	mn := awsAnalyzer(NewOfflineCalculator("us-east-1").WithContract(edp10())).estimateMigrationCost(ctx, stats, 1000)
	if !closeTo(mn.TotalCost, 0.9*ml.TotalCost) {
		t.Errorf("migration: net $%v, want 90%% of list $%v", mn.TotalCost, ml.TotalCost)
	}
}

// TestS3Analyzer_NonAWSProviderIgnoresTheContract: a contract is with AWS, so
// it never changes an S3-compatible provider's price.
func TestS3Analyzer_NonAWSProviderIgnoresTheContract(t *testing.T) {
	ctx := context.Background()
	stats := mixedBucket()
	for _, p := range []StorageProvider{ProviderWasabi, ProviderBackblazeB2, ProviderMinIO} {
		list, err := NewS3AnalyzerWithProvider(NewCalculator("us-east-1"), nil, "us-east-1", p).calculateCurrentCosts(ctx, stats)
		if err != nil {
			t.Fatal(err)
		}
		net, err := NewS3AnalyzerWithProvider(NewCalculator("us-east-1").WithContract(edp10()), nil, "us-east-1", p).calculateCurrentCosts(ctx, stats)
		if err != nil {
			t.Fatal(err)
		}
		if net.TotalMonthlyCost != list.TotalMonthlyCost || net.RequestCosts != list.RequestCosts {
			t.Errorf("%s: with an AWS contract $%v (requests $%v), without $%v ($%v)", p, net.TotalMonthlyCost, net.RequestCosts, list.TotalMonthlyCost, list.RequestCosts)
		}
	}
}

// TestS3Analyzer_EveryTablePriceIsNamed: each price taken from the table is
// reported, requests and monitoring included, so the warning on stderr covers
// them. The flat request rates said nothing.
func TestS3Analyzer_EveryTablePriceIsNamed(t *testing.T) {
	var got []pricingfallback.Fallback
	c := NewOfflineCalculator("us-east-1").WarnFallbacks(func(f pricingfallback.Fallback) { got = append(got, f) })
	a := awsAnalyzer(c)
	ctx := context.Background()
	stats := mixedBucket()
	if _, err := a.calculateCurrentCosts(ctx, stats); err != nil {
		t.Fatal(err)
	}
	a.estimateMigrationCost(ctx, stats, 1000)
	seen := map[string]bool{}
	for _, f := range got {
		seen[string(f.Class)+" "+string(f.Component)] = true
	}
	for _, want := range []string{
		"STANDARD_IA storage", "STANDARD_IA requests", "STANDARD requests",
		"DEEP_ARCHIVE requests", "INTELLIGENT_TIERING monitoring",
	} {
		if !seen[want] {
			t.Errorf("no fallback reported for %s; got %v", want, seen)
		}
	}
}

// liveRequestsAt serves the recorded us-east-1 storage and request price lists,
// with the STANDARD_IA GET price changed to usdPerRequest, so a live price is
// told from the table's.
func liveRequestsAt(t *testing.T, usdPerRequest string) *pricing.Service {
	t.Helper()
	f := newFixturePricingClient(t,
		filepath.Join("..", "pricing", "testdata", "pricelist-s3-storage-us-east-1.recorded.json"),
		filepath.Join("..", "pricing", "testdata", "pricelist-s3-api-request-us-east-1.recorded.json"))
	changed := false
	for _, p := range f.products {
		product, _ := p["product"].(map[string]any)
		attrs, _ := product["attributes"].(map[string]any)
		if attrs["usagetype"] != "Requests-SIA-Tier2" {
			continue
		}
		terms, _ := p["terms"].(map[string]any)
		onDemand, _ := terms["OnDemand"].(map[string]any)
		for _, term := range onDemand {
			dims, _ := term.(map[string]any)["priceDimensions"].(map[string]any)
			for _, d := range dims {
				d.(map[string]any)["pricePerUnit"] = map[string]any{"USD": usdPerRequest}
				changed = true
			}
		}
	}
	if !changed {
		t.Fatal("the recording has no Requests-SIA-Tier2 product to change")
	}
	return pricing.NewService(f)
}

// TestS3Analyzer_RequestsPricedLive: requests are priced from the Price List
// when it answers.
func TestS3Analyzer_RequestsPricedLive(t *testing.T) {
	stats := bucketOf(tier{types.ObjectStorageClassStandardIa, 1_000_000, 1_000_000 * 256 * kib})
	c := NewCalculatorWithPricing("us-east-1", liveRequestsAt(t, "0.0000070000")) // $0.007 per 1,000
	got, err := awsAnalyzer(c).calculateCurrentCosts(context.Background(), stats)
	if err != nil {
		t.Fatal(err)
	}
	if want := 100*0.007 + 10*pricingfallback.PutRequestPrice(config.StorageClassStandard); !closeTo(got.RequestCosts, want) {
		t.Errorf("request costs $%v, want $%v: 100,000 GETs at the live $0.007 per 1,000", got.RequestCosts, want)
	}
}

// TestS3Analyzer_FailingPriceListFallsBack: a Price List that can't be
// reached prices from the table, and each price says why.
func TestS3Analyzer_FailingPriceListFallsBack(t *testing.T) {
	var reasons []pricingfallback.Reason
	c := NewCalculatorWithPricing("us-east-1", pricing.NewService(failingPricing{})).
		WarnFallbacks(func(f pricingfallback.Fallback) { reasons = append(reasons, f.Reason) })
	stats := bucketOf(tier{types.ObjectStorageClassStandardIa, 1_000_000, 1_000_000 * 256 * kib})
	got, err := awsAnalyzer(c).calculateCurrentCosts(context.Background(), stats)
	if err != nil {
		t.Fatal(err)
	}
	if want := 100*pricingfallback.GetRequestPrice(config.StorageClassStandardIA) + 10*pricingfallback.PutRequestPrice(config.StorageClassStandard); !closeTo(got.RequestCosts, want) {
		t.Errorf("request costs $%v, want the table's $%v", got.RequestCosts, want)
	}
	// Storage, the GETs and the LISTs.
	if len(reasons) < 3 {
		t.Fatalf("%d prices said they came from the table, want storage, GET and LIST: %v", len(reasons), reasons)
	}
	for _, r := range reasons {
		if r != pricingfallback.ReasonUnreachable {
			t.Errorf("reason %q, want %q", r, pricingfallback.ReasonUnreachable)
		}
	}
}

// failingPricing is a Price List that can't be reached.
type failingPricing struct{}

func (failingPricing) GetProducts(context.Context, *awspricing.GetProductsInput, ...func(*awspricing.Options)) (*awspricing.GetProductsOutput, error) {
	return nil, errors.New("dial tcp: no route to host")
}
