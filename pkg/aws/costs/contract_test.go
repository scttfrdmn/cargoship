package costs

import (
	"context"
	"math"
	"reflect"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// #1391 PR 3: estimate prices net of the contract pricing, through the same
// pricing.Contract as the budget gate, with each total's list price beside.

func usd(v float64) *float64 { return &v }

func contractCalc(cfg config.PricingConfig) *Calculator {
	return NewOfflineCalculator("us-east-1").WithContract(pricing.NewContract(&cfg))
}

func oneArchive(class config.StorageClass) []s3.Archive {
	return []s3.Archive{{Key: "a.tar.zst", Size: 1024 * 1024 * 1024 * 1024, StorageClass: class}}
}

// TestEstimateArchives_NetOfTheContract: the totals are net, each _list_net
// gives the list price, and the discounts are named.
func TestEstimateArchives_NetOfTheContract(t *testing.T) {
	ctx := context.Background()
	list, err := NewOfflineCalculator("us-east-1").EstimateArchives(ctx, oneArchive(config.StorageClassGlacier))
	if err != nil {
		t.Fatal(err)
	}
	net, err := contractCalc(config.PricingConfig{Discounts: []config.Discount{
		{Name: "EDP", Percent: 10},
		{Name: "PPA archive", Percent: 20, StorageClasses: []config.StorageClass{config.StorageClassGlacier}, Components: []string{"storage"}},
	}}).EstimateArchives(ctx, oneArchive(config.StorageClassGlacier))
	if err != nil {
		t.Fatal(err)
	}

	if !near(net.TotalMonthlyCost, list.TotalMonthlyCost*0.9*0.8) {
		t.Errorf("monthly %v, want 72%% of list %v", net.TotalMonthlyCost, list.TotalMonthlyCost)
	}
	if !near(net.TotalUploadCost, list.TotalUploadCost*0.9) {
		t.Errorf("upload %v, want 90%% of list %v: the storage PPA isn't for requests", net.TotalUploadCost, list.TotalUploadCost)
	}
	if want := pricing.NewAmount(list.TotalMonthlyCost, net.TotalMonthlyCost); net.TotalMonthlyCostListNet != want {
		t.Errorf("TotalMonthlyCostListNet = %+v, want %+v", net.TotalMonthlyCostListNet, want)
	}
	if want := pricing.NewAmount(list.TotalAnnualCost, net.TotalAnnualCost); net.TotalAnnualCostListNet != want {
		t.Errorf("TotalAnnualCostListNet = %+v, want %+v", net.TotalAnnualCostListNet, want)
	}
	if want := pricing.NewAmount(list.TotalUploadCost, net.TotalUploadCost); net.TotalUploadCostListNet != want {
		t.Errorf("TotalUploadCostListNet = %+v, want %+v", net.TotalUploadCostListNet, want)
	}
	// Every class's row: GLACIER takes both, the others the EDP only.
	for _, class := range pricingfallback.Classes() {
		got := net.StorageCostsListNet[breakdownKey(class)]
		want := 0.9
		if class == config.StorageClassGlacier {
			want = 0.72
		}
		if !near(got.ListCost, list.StorageCosts.For(class)) || !near(got.NetCost, want*got.ListCost) || !near(got.NetCost, net.StorageCosts.For(class)) {
			t.Errorf("%s: %+v, list %v", class, got, list.StorageCosts.For(class))
		}
	}
	if !near(net.StorageCostsListNet["total"].NetCost, net.StorageCosts.Total) {
		t.Errorf("total: %+v vs %v", net.StorageCostsListNet["total"], net.StorageCosts.Total)
	}
	if want := []string{"EDP", "PPA archive"}; !reflect.DeepEqual(net.DiscountsApplied, want) {
		t.Errorf("DiscountsApplied = %v, want %v", net.DiscountsApplied, want)
	}

	// No contract: list = net, nothing applied.
	if list.TotalMonthlyCostListNet.Savings != 0 || list.DiscountsApplied != nil || list.StorageCostsListNet["glacier"].Savings != 0 {
		t.Errorf("without a contract: %+v %v", list.TotalMonthlyCostListNet, list.DiscountsApplied)
	}
}

// TestEstimateArchives_OverrideIsNetAndCustom: an override is the net price,
// no discount stacks on it, and price_sources says it is the user's.
func TestEstimateArchives_OverrideIsNetAndCustom(t *testing.T) {
	ctx := context.Background()
	est, err := contractCalc(config.PricingConfig{
		Discounts:      []config.Discount{{Name: "EDP", Percent: 10}},
		PriceOverrides: map[config.StorageClass]config.PriceOverride{config.StorageClassDeepArchive: {StoragePerGBMonth: usd(0.0008)}},
	}).EstimateArchives(ctx, oneArchive(config.StorageClassDeepArchive))
	if err != nil {
		t.Fatal(err)
	}
	if !near(est.TotalMonthlyCost, 1024*0.0008) {
		t.Errorf("monthly %v, want 1 TB at the override's $0.0008", est.TotalMonthlyCost)
	}
	if !near(est.TotalMonthlyCostListNet.ListCost, 1024*pricingfallback.StoragePrice(config.StorageClassDeepArchive)) {
		t.Errorf("list %v, want the table's DEEP_ARCHIVE price", est.TotalMonthlyCostListNet.ListCost)
	}
	if got := est.PriceSources[pricingfallback.ComponentStorage]["DEEP_ARCHIVE"]; got != pricingfallback.SourceCustom {
		t.Errorf("source %q, want %q", got, pricingfallback.SourceCustom)
	}
	if got := est.PriceSources[pricingfallback.ComponentStorage]["STANDARD"]; got != pricingfallback.SourceTable {
		t.Errorf("STANDARD source %q, want the table's", got)
	}
	// The per-class table prices STANDARD first.
	want := []string{"EDP", "cost_control.pricing.price_overrides.DEEP_ARCHIVE.storage_per_gb_month"}
	if !reflect.DeepEqual(est.DiscountsApplied, want) {
		t.Errorf("DiscountsApplied = %v, want %v", est.DiscountsApplied, want)
	}
}

// TestRestoreAndMonitoring_NetOfTheContract: retrieval and monitoring fees are
// priced through the contract too.
func TestRestoreAndMonitoring_NetOfTheContract(t *testing.T) {
	ctx := context.Background()
	list := NewOfflineCalculator("us-east-1")
	c := contractCalc(config.PricingConfig{
		Discounts: []config.Discount{{Name: "retrieval PPA", Percent: 50, Components: []string{"retrieval", "monitoring"}}},
		PriceOverrides: map[config.StorageClass]config.PriceOverride{
			config.StorageClassGlacier:            {RetrievalPerGB: usd(0.001)},
			config.StorageClassIntelligentTiering: {MonitoringPer1000Objects: usd(0.001)},
		},
	})
	lr := list.calculateRestoreCost(ctx, config.StorageClassGlacier, "Standard", 1000, 100, 0)
	nr := c.calculateRestoreCost(ctx, config.StorageClassGlacier, "Standard", 1000, 100, 0)
	if !near(nr.RestorePerGBCost, 100*0.001) {
		t.Errorf("per GB %v, want the override's $0.001 x 100 GB", nr.RestorePerGBCost)
	}
	if !near(nr.RestoreRequestCost, lr.RestoreRequestCost*0.5) {
		t.Errorf("requests %v, want half of %v: the per-GB override isn't the requests'", nr.RestoreRequestCost, lr.RestoreRequestCost)
	}
	da := c.calculateRestoreCost(ctx, config.StorageClassDeepArchive, "Bulk", 1000, 100, 0)
	dl := list.calculateRestoreCost(ctx, config.StorageClassDeepArchive, "Bulk", 1000, 100, 0)
	if !near(da.RestorePerGBCost, dl.RestorePerGBCost*0.5) {
		t.Errorf("DEEP_ARCHIVE per GB %v, want half of %v", da.RestorePerGBCost, dl.RestorePerGBCost)
	}

	// 1,000 objects of 1 MB in INTELLIGENT_TIERING: monitored at $0.001 per 1,000.
	if got := c.monitoringCost(config.StorageClassIntelligentTiering, 1000, 1000.0/1024, nil); !near(got, 0.001) {
		t.Errorf("monitoring %v, want the override's $0.001", got)
	}
	if got := c.PriceSources()[pricingfallback.ComponentMonitoring]["INTELLIGENT_TIERING"]; got != pricingfallback.SourceCustom {
		t.Errorf("monitoring source %q", got)
	}
}

// TestWithoutContract_SharesPricesNotTheContract: the list calculator prices
// as c does, with no contract.
func TestWithoutContract_SharesPricesNotTheContract(t *testing.T) {
	c := contractCalc(config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 10}}})
	l := c.withoutContract()
	if l.contract != nil || l.region != c.region || l.offline != c.offline {
		t.Fatalf("withoutContract = %+v", l)
	}
	ctx := context.Background()
	if got, want := l.calculateStorageCost(ctx, 1, config.StorageClassStandard), pricingfallback.StoragePrice(config.StorageClassStandard); math.Abs(got-want) > 1e-15 {
		t.Errorf("list storage %v, want %v", got, want)
	}
	if len(l.DiscountsApplied()) != 0 {
		t.Error("the list calculator applied a discount")
	}
}
