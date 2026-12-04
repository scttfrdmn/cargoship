package costs

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// #1397: the analysis gives each AWS cost at list and net, as estimate does
// (#1391): the figure is net, its _list_net beside it.

// TestAnalyzeStats_ListNet: every cost and its _list_net agree, the list is
// the analysis without the contract, and the discounts are named.
func TestAnalyzeStats_ListNet(t *testing.T) {
	ctx := context.Background()
	stats := mixedBucket()
	list, err := awsAnalyzer(NewOfflineCalculator("us-east-1")).analyzeStats(ctx, stats)
	if err != nil {
		t.Fatal(err)
	}
	net, err := awsAnalyzer(NewOfflineCalculator("us-east-1").WithContract(edp10())).analyzeStats(ctx, stats)
	if err != nil {
		t.Fatal(err)
	}

	checks := []struct {
		name     string
		got      pricing.Amount
		net      float64
		listCost float64
	}{
		{"current storage", net.CurrentCosts.StorageCostListNet, net.CurrentCosts.StorageCost, list.CurrentCosts.StorageCost},
		{"current monitoring", net.CurrentCosts.MonitoringFeesListNet, net.CurrentCosts.MonitoringFees, list.CurrentCosts.MonitoringFees},
		{"current requests", net.CurrentCosts.RequestCostsListNet, net.CurrentCosts.RequestCosts, list.CurrentCosts.RequestCosts},
		{"current monthly", net.CurrentCosts.TotalMonthlyCostListNet, net.CurrentCosts.TotalMonthlyCost, list.CurrentCosts.TotalMonthlyCost},
		{"current annual", net.CurrentCosts.TotalAnnualCostListNet, net.CurrentCosts.TotalAnnualCost, list.CurrentCosts.TotalAnnualCost},
		{"projected storage", net.ProjectedCosts.StorageCostListNet, net.ProjectedCosts.StorageCost, list.ProjectedCosts.StorageCost},
		{"projected monitoring", net.ProjectedCosts.MonitoringFeesListNet, net.ProjectedCosts.MonitoringFees, list.ProjectedCosts.MonitoringFees},
		{"projected monthly", net.ProjectedCosts.TotalMonthlyCostListNet, net.ProjectedCosts.TotalMonthlyCost, list.ProjectedCosts.TotalMonthlyCost},
		{"projected annual", net.ProjectedCosts.TotalAnnualCostListNet, net.ProjectedCosts.TotalAnnualCost, list.ProjectedCosts.TotalAnnualCost},
		{"monthly savings", net.Savings.MonthlySavingsListNet, net.Savings.MonthlySavings, list.Savings.MonthlySavings},
		{"annual savings", net.Savings.AnnualSavingsListNet, net.Savings.AnnualSavings, list.Savings.AnnualSavings},
		{"migration GETs", net.MigrationCost.GetRequestCostListNet, net.MigrationCost.GetRequestCost, list.MigrationCost.GetRequestCost},
		{"migration PUTs", net.MigrationCost.PutRequestCostListNet, net.MigrationCost.PutRequestCost, list.MigrationCost.PutRequestCost},
		{"migration total", net.MigrationCost.TotalCostListNet, net.MigrationCost.TotalCost, list.MigrationCost.TotalCost},
	}
	for _, c := range checks {
		if c.got.NetCost != c.net {
			t.Errorf("%s: _list_net net %v, the figure %v", c.name, c.got.NetCost, c.net)
		}
		if !closeTo(c.got.ListCost, c.listCost) {
			t.Errorf("%s: list %v, the analysis without the contract %v", c.name, c.got.ListCost, c.listCost)
		}
		if !closeTo(c.got.NetCost, 0.9*c.got.ListCost) || !closeTo(c.got.Savings, c.got.ListCost-c.got.NetCost) {
			t.Errorf("%s: %+v, want net 90%% of list", c.name, c.got)
		}
	}
	for class, a := range net.CurrentCosts.ByStorageClassListNet {
		if a.NetCost != net.CurrentCosts.ByStorageClass[class] || !closeTo(a.ListCost, list.CurrentCosts.ByStorageClass[class]) {
			t.Errorf("%s: %+v, net %v, list %v", class, a, net.CurrentCosts.ByStorageClass[class], list.CurrentCosts.ByStorageClass[class])
		}
	}
	if len(net.CurrentCosts.ByStorageClassListNet) != len(stats.StorageClassCounts) {
		t.Errorf("by_storage_class_list_net %v, want one per class", net.CurrentCosts.ByStorageClassListNet)
	}
	if want := []string{"EDP"}; !reflect.DeepEqual(net.DiscountsApplied, want) {
		t.Errorf("DiscountsApplied %v, want %v", net.DiscountsApplied, want)
	}

	// Without a contract: list = net, nothing applied.
	if list.CurrentCosts.TotalMonthlyCostListNet.Savings != 0 || list.MigrationCost.TotalCostListNet.Savings != 0 || list.DiscountsApplied != nil {
		t.Errorf("without a contract: %+v %+v %v", list.CurrentCosts.TotalMonthlyCostListNet, list.MigrationCost.TotalCostListNet, list.DiscountsApplied)
	}
}

// TestAnalyzeStats_PriceSources: the analysis says where each AWS price came
// from, and the table's date when any did.
func TestAnalyzeStats_PriceSources(t *testing.T) {
	ctx := context.Background()
	got, err := awsAnalyzer(NewOfflineCalculator("us-east-1")).analyzeStats(ctx, mixedBucket())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		component pricingfallback.Component
		key       string
	}{
		{pricingfallback.ComponentStorage, "STANDARD_IA"},
		{pricingfallback.ComponentRequests, "STANDARD_IA GET"},
		{pricingfallback.ComponentRequests, "STANDARD PUT"}, // the LISTs
		{pricingfallback.ComponentRequests, "DEEP_ARCHIVE PUT"},
		{pricingfallback.ComponentMonitoring, "INTELLIGENT_TIERING"},
	} {
		if src := got.PriceSources[want.component][want.key]; src != pricingfallback.SourceTable {
			t.Errorf("price_sources.%s[%q] = %q, want %q", want.component, want.key, src, pricingfallback.SourceTable)
		}
	}
	if got.FallbackVerifiedOn != pricingfallback.VerifiedOn {
		t.Errorf("fallback_table_verified_on %q, want %q", got.FallbackVerifiedOn, pricingfallback.VerifiedOn)
	}
	if got.ProviderRates != "" {
		t.Errorf("AWS has provider_rates %q", got.ProviderRates)
	}

	// A live Price List: the request price is the API's.
	live, err := awsAnalyzer(NewCalculatorWithPricing("us-east-1", liveRequestsAt(t, "0.0000070000"))).
		analyzeStats(ctx, bucketOf(tier{types.ObjectStorageClassStandardIa, 1000, 1000 * 256 * kib}))
	if err != nil {
		t.Fatal(err)
	}
	if src := live.PriceSources[pricingfallback.ComponentRequests]["STANDARD_IA GET"]; src != pricingfallback.SourceLive {
		t.Errorf("live STANDARD_IA GET source %q, want %q", src, pricingfallback.SourceLive)
	}
	if live.FallbackVerifiedOn != "" {
		t.Errorf("every price was live, but fallback_table_verified_on is %q", live.FallbackVerifiedOn)
	}
}

// TestAnalyzeStats_OverridesAndClassDiscounts: a price override is the net
// price and the user's source; a class discount reaches that class's prices,
// and a LIST only through STANDARD, whose rate it is billed at.
func TestAnalyzeStats_OverridesAndClassDiscounts(t *testing.T) {
	ctx := context.Background()
	cfg := config.PricingConfig{
		Discounts: []config.Discount{{Name: "PPA archive", Percent: 50, StorageClasses: []config.StorageClass{config.StorageClassDeepArchive}}},
		PriceOverrides: map[config.StorageClass]config.PriceOverride{
			config.StorageClassStandardIA: {GetPer1000: usd(0.0002)},
		},
	}
	stats := bucketOf(
		tier{types.ObjectStorageClassStandardIa, 100_000, 100_000 * 256 * kib},
		tier{types.ObjectStorageClassDeepArchive, 10_000, 100 * gib},
	)
	got, err := awsAnalyzer(NewOfflineCalculator("us-east-1").WithContract(pricing.NewContract(&cfg))).analyzeStats(ctx, stats)
	if err != nil {
		t.Fatal(err)
	}
	// Requests: 10,000 STANDARD_IA GETs at the override, 1,000 DEEP_ARCHIVE
	// GETs at half the table's, 1,100 LISTs at STANDARD's full rate.
	want := 10*0.0002 + 1*0.5*pricingfallback.GetRequestPrice(config.StorageClassDeepArchive) +
		1.1*pricingfallback.PutRequestPrice(config.StorageClassStandard)
	if !closeTo(got.CurrentCosts.RequestCosts, want) {
		t.Errorf("request costs $%v, want $%v", got.CurrentCosts.RequestCosts, want)
	}
	if src := got.PriceSources[pricingfallback.ComponentRequests]["STANDARD_IA GET"]; src != pricingfallback.SourceCustom {
		t.Errorf("STANDARD_IA GET source %q, want %q", src, pricingfallback.SourceCustom)
	}
	// The DEEP_ARCHIVE discount halves the class's price. S3 bills 8 KB of
	// each object's overhead at STANDARD's, which it doesn't reach (#1445).
	da := got.CurrentCosts.ByStorageClassListNet[string(types.ObjectStorageClassDeepArchive)]
	overhead := 10_000 * 8.0 / (1024 * 1024) * pricingfallback.StoragePrice(config.StorageClassStandard)
	if !closeTo(da.NetCost, 0.5*(da.ListCost-overhead)+overhead) {
		t.Errorf("DEEP_ARCHIVE storage %+v, want half off all but the STANDARD-priced overhead ($%v)", da, overhead)
	}
	if sia := got.CurrentCosts.ByStorageClassListNet[string(types.ObjectStorageClassStandardIa)]; sia.Savings != 0 {
		t.Errorf("STANDARD_IA storage %+v: no discount applies to it", sia)
	}
	// Classes are priced in order: DEEP_ARCHIVE first.
	want2 := []string{"PPA archive", "cost_control.pricing.price_overrides.STANDARD_IA.get_per_1000"}
	if !reflect.DeepEqual(got.DiscountsApplied, want2) {
		t.Errorf("DiscountsApplied %v, want %v", got.DiscountsApplied, want2)
	}
}

// TestAnalyzeStats_NonAWSSaysHowItIsPriced: a provider other than AWS says it
// is priced from CargoShip's flat rates, which the contract doesn't change,
// and lists no AWS price source.
func TestAnalyzeStats_NonAWSSaysHowItIsPriced(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		provider StorageProvider
		want     string
	}{
		{ProviderWasabi, "Wasabi: CargoShip's built-in flat rates ($5.99 per TB-month; requests included)"},
		{ProviderBackblazeB2, "Backblaze B2: CargoShip's built-in flat rates ($5.00 per TB-month; $0.004 per 1,000 GET"},
		{ProviderMinIO, "every cost is $0"},
		{ProviderCustom, "CargoShip has no rates for it, so every cost is $0"},
	} {
		a := NewS3AnalyzerWithProvider(NewCalculator("us-east-1").WithContract(edp10()), nil, "us-east-1", tc.provider)
		got, err := a.analyzeStats(ctx, mixedBucket())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got.ProviderRates, tc.want) {
			t.Errorf("%s: provider_rates %q, want it to contain %q", tc.provider, got.ProviderRates, tc.want)
		}
		if tc.provider == ProviderWasabi || tc.provider == ProviderBackblazeB2 {
			if !strings.Contains(got.ProviderRates, "cost_control.pricing applies only to AWS") {
				t.Errorf("%s: provider_rates %q doesn't say the contract is AWS's", tc.provider, got.ProviderRates)
			}
		}
		if len(got.PriceSources) != 0 || got.DiscountsApplied != nil || got.FallbackVerifiedOn != "" {
			t.Errorf("%s: AWS pricing reported: %v %v %q", tc.provider, got.PriceSources, got.DiscountsApplied, got.FallbackVerifiedOn)
		}
		if got.CurrentCosts.TotalMonthlyCostListNet.Savings != 0 || got.MigrationCost.TotalCostListNet.Savings != 0 {
			t.Errorf("%s: the contract changed a price: %+v", tc.provider, got.CurrentCosts.TotalMonthlyCostListNet)
		}
	}
	// custom used AWS's flat request rates for a provider CargoShip knows
	// nothing of; now it is $0 throughout.
	got, err := NewS3AnalyzerWithProvider(NewCalculator("us-east-1"), nil, "us-east-1", ProviderCustom).analyzeStats(ctx, mixedBucket())
	if err != nil {
		t.Fatal(err)
	}
	if got.CurrentCosts.TotalMonthlyCost != 0 || got.MigrationCost.TotalCost != 0 {
		t.Errorf("custom: monthly $%v, migration $%v, want $0", got.CurrentCosts.TotalMonthlyCost, got.MigrationCost.TotalCost)
	}
}

// TestGetProviderPricing_NoAWSRates: AWS has no flat rates: the calculator
// prices it (#237, #1397).
func TestGetProviderPricing_NoAWSRates(t *testing.T) {
	if p := GetProviderPricing(ProviderAWS, "us-east-1"); p != nil {
		t.Errorf("GetProviderPricing(aws) = %+v, want nil", p)
	}
}

// TestAnalyzeStats_EmptyBucketEncodes: an empty bucket makes no NaN, which
// encoding/json refuses.
func TestAnalyzeStats_EmptyBucketEncodes(t *testing.T) {
	for _, p := range []StorageProvider{ProviderAWS, ProviderWasabi} {
		got, err := NewS3AnalyzerWithProvider(NewOfflineCalculator("us-east-1"), nil, "us-east-1", p).analyzeStats(context.Background(), bucketOf())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := json.Marshal(got); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}
