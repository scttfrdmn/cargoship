package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// #1397: analyze's output gives list, net and savings, as estimate's does
// (#1391), and says where its prices came from.

// analysisAt is an analysis whose every cost is list, net is 90% of it.
func analysisAt(list float64) *costs.S3AnalysisResult {
	a := pricingpkg.NewAmount(list, 0.9*list)
	return &costs.S3AnalysisResult{
		BucketName:  "b",
		Region:      "us-east-1",
		Provider:    costs.ProviderAWS,
		BucketStats: &s3pkg.BucketStats{ObjectCount: 1000, TotalSize: 1 << 30},
		CurrentCosts: &costs.CurrentCostBreakdown{
			StorageCost: a.NetCost, StorageCostListNet: a,
			MonitoringFees: a.NetCost, MonitoringFeesListNet: a,
			RequestCosts: a.NetCost, RequestCostsListNet: a,
			TotalMonthlyCost: a.NetCost, TotalMonthlyCostListNet: a,
			TotalAnnualCost: a.NetCost, TotalAnnualCostListNet: a,
		},
		ProjectedCosts: &costs.ProjectedCostBreakdown{
			StorageCost: a.NetCost, StorageCostListNet: a,
			MonitoringFees: a.NetCost / 2, MonitoringFeesListNet: a.Times(0.5),
			TotalMonthlyCost: a.NetCost, TotalMonthlyCostListNet: a,
		},
		Savings:          &costs.SavingsAnalysis{MonthlySavings: 1.8, MonthlySavingsListNet: pricingpkg.NewAmount(2, 1.8), PaybackPeriodDays: 3},
		MigrationCost:    &costs.MigrationCostEstimate{TotalCost: a.NetCost, TotalCostListNet: a},
		DiscountsApplied: []string{"EDP"},
		PriceSources:     pricingfallback.Sources{pricingfallback.ComponentStorage: {"STANDARD": pricingfallback.SourceLive}},
	}
}

// TestAnalyzeTable_ListNetWithAContract: with contract pricing, each cost is
// net with its list price and savings beside, and the discounts are named.
func TestAnalyzeTable_ListNetWithAContract(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, outputAnalysisTable(&buf, analysisAt(10), true, true))
	out := buf.String()
	for _, want := range []string{
		"Storage Cost:         $9.00 net (list $10.00, savings $1.00)",
		"Request Costs:        $9.00 net (list $10.00, savings $1.00)  (estimated)",
		"$9.00 net (list $10.00, savings $1.00)", // the monthly and annual totals
		"Discounts applied: EDP",
		"Net is after your cost_control.pricing.",
		"Prices: live, from the AWS Price List",
		"$1.80 net ($2.00 at list prices)",
		"Storage:            $9.00 net (list $10.00, savings $1.00) (same)",
	} {
		assert.Contains(t, out, want)
	}
	assert.Equal(t, 1, strings.Count(out, "One-time Migration Cost"))
	assert.Regexp(t, `One-time Migration Cost.*\$9\.00.* net \(list \$10\.00, savings \$1\.00\)`, out)
}

// TestAnalyzeTable_NoContractIsAsBefore: without contract pricing, and with
// no savings, there are no list notes, only the Prices line.
func TestAnalyzeTable_NoContractIsAsBefore(t *testing.T) {
	r := analysisAt(10)
	for _, a := range []*pricingpkg.Amount{
		&r.CurrentCosts.StorageCostListNet, &r.CurrentCosts.MonitoringFeesListNet, &r.CurrentCosts.RequestCostsListNet,
		&r.CurrentCosts.TotalMonthlyCostListNet, &r.CurrentCosts.TotalAnnualCostListNet, &r.MigrationCost.TotalCostListNet,
		&r.ProjectedCosts.TotalMonthlyCostListNet, &r.Savings.MonthlySavingsListNet,
	} {
		*a = pricingpkg.NewAmount(a.NetCost, a.NetCost)
	}
	r.DiscountsApplied = nil
	var buf bytes.Buffer
	require.NoError(t, outputAnalysisTable(&buf, r, true, false))
	out := buf.String()
	assert.NotContains(t, out, " net (list")
	assert.NotContains(t, out, "at list prices")
	assert.NotContains(t, out, "Discounts applied")
	assert.Contains(t, out, "Storage Cost:         $9.00\n")
	assert.Contains(t, out, "Prices: live, from the AWS Price List")
}

// TestAnalyzeTable_NonAWSSaysHowItIsPriced: another provider's costs show no
// list notes even with a contract, and Prices names its flat rates.
func TestAnalyzeTable_NonAWSSaysHowItIsPriced(t *testing.T) {
	r := analysisAt(10)
	r.Provider = costs.ProviderWasabi
	r.PriceSources, r.DiscountsApplied = nil, nil
	r.ProviderRates = costs.GetProviderPricing(costs.ProviderWasabi, "").Describe()
	var buf bytes.Buffer
	require.NoError(t, outputAnalysisTable(&buf, r, true, true))
	out := buf.String()
	assert.Contains(t, out, "Prices: Wasabi: CargoShip's built-in flat rates ($5.99 per TB-month; requests included)")
	assert.Contains(t, out, "cost_control.pricing applies only to AWS")
	assert.NotContains(t, out, "Net is after your cost_control.pricing")
	assert.NotContains(t, out, " net (list", "a contract never prices another provider")
}

// TestAnalyzeTable_EmptyBucketPrices: an empty bucket needs no prices, and
// says so rather than naming price overrides it didn't use.
func TestAnalyzeTable_EmptyBucketPrices(t *testing.T) {
	r := analysisAt(0)
	r.PriceSources = nil
	assert.Equal(t, "none needed: the bucket holds no objects", analysisPrices(r))
}

// TestAnalyzeJSON_ListNet: the JSON gives each figure's _list_net, the
// discounts and the price sources.
func TestAnalyzeJSON_ListNet(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, outputAnalysisJSON(&buf, analysisAt(10)))
	var got struct {
		CurrentCosts struct {
			TotalMonthlyCost        float64            `json:"total_monthly_cost"`
			TotalMonthlyCostListNet pricingpkg.Amount  `json:"total_monthly_cost_list_net"`
			RequestCostsListNet     *pricingpkg.Amount `json:"request_costs_list_net"`
			MonitoringFeesListNet   *pricingpkg.Amount `json:"monitoring_fees_list_net"`
			StorageCostListNet      *pricingpkg.Amount `json:"storage_cost_list_net"`
		} `json:"current_costs"`
		ProjectedCosts struct {
			TotalMonthlyCostListNet *pricingpkg.Amount `json:"total_monthly_cost_list_net"`
		} `json:"projected_costs"`
		Savings struct {
			MonthlySavingsListNet *pricingpkg.Amount `json:"monthly_savings_list_net"`
		} `json:"savings"`
		MigrationCost struct {
			TotalCostListNet *pricingpkg.Amount `json:"total_cost_list_net"`
		} `json:"migration_cost"`
		DiscountsApplied []string                     `json:"discounts_applied"`
		PriceSources     map[string]map[string]string `json:"price_sources"`
	}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got), buf.String())
	assert.InDelta(t, 9.0, got.CurrentCosts.TotalMonthlyCost, 1e-9)
	assert.InDelta(t, 10, got.CurrentCosts.TotalMonthlyCostListNet.ListCost, 1e-9)
	assert.InDelta(t, 9, got.CurrentCosts.TotalMonthlyCostListNet.NetCost, 1e-9)
	assert.InDelta(t, 1, got.CurrentCosts.TotalMonthlyCostListNet.Savings, 1e-9)
	for name, a := range map[string]*pricingpkg.Amount{
		"request_costs_list_net": got.CurrentCosts.RequestCostsListNet, "monitoring_fees_list_net": got.CurrentCosts.MonitoringFeesListNet,
		"storage_cost_list_net": got.CurrentCosts.StorageCostListNet, "projected total_monthly_cost_list_net": got.ProjectedCosts.TotalMonthlyCostListNet,
		"monthly_savings_list_net": got.Savings.MonthlySavingsListNet, "migration total_cost_list_net": got.MigrationCost.TotalCostListNet,
	} {
		assert.NotNil(t, a, name)
	}
	assert.Equal(t, []string{"EDP"}, got.DiscountsApplied)
	assert.Equal(t, pricingfallback.SourceLive, got.PriceSources["storage"]["STANDARD"])
}

// TestAnalyzeCalculator_AWSOnly: analyze reads the AWS Price List, with
// --profile's credentials, only for AWS. Another provider's credentials are
// its own, and its prices aren't AWS's.
func TestAnalyzeCalculator_AWSOnly(t *testing.T) {
	var profiles []string
	orig := newLivePricingClient
	newLivePricingClient = func(_ context.Context, profile string) (pricingpkg.PricingClient, error) {
		profiles = append(profiles, profile)
		return nil, errors.New("not in tests")
	}
	t.Cleanup(func() { newLivePricingClient = orig })
	origProfile := analyzeProfile
	analyzeProfile = "research"
	t.Cleanup(func() { analyzeProfile = origProfile })

	cmd := &cobra.Command{}
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	for _, p := range []costs.StorageProvider{costs.ProviderWasabi, costs.ProviderBackblazeB2, costs.ProviderMinIO, costs.ProviderCustom} {
		require.NotNil(t, analyzeCalculator(context.Background(), cmd, p, "us-east-1"))
	}
	assert.Empty(t, profiles, "a provider other than AWS read the AWS Price List")

	calc := analyzeCalculator(context.Background(), cmd, costs.ProviderAWS, "us-east-1")
	assert.Equal(t, []string{"research"}, profiles, "AWS reads the Price List with --profile's credentials")
	// The client couldn't be made, so a price is the table's, and says so on
	// the command's stderr.
	_, err := calc.EstimateArchives(context.Background(), []s3pkg.Archive{{Size: 1 << 30}})
	require.NoError(t, err)
	assert.Contains(t, stderr.String(), "STANDARD storage priced from CargoShip's built-in table")
	assert.Contains(t, stderr.String(), "not in tests")
}

// TestPriceNotes_OncePerPriceAndBounded: the dashboard notes each price from
// the table once, without the error's detail, and at most maxPriceNotes of
// them.
func TestPriceNotes_OncePerPriceAndBounded(t *testing.T) {
	var n priceNotes
	f := pricingfallback.Fallback{Class: "STANDARD", Component: pricingfallback.ComponentStorage, Reason: pricingfallback.ReasonUnreachable, Err: errors.New("long detail")}
	n.add(f)
	n.add(f)
	assert.Equal(t, []string{"STANDARD storage: the AWS Price List API couldn't be reached (CargoShip's built-in table)"}, n.lines())
	for _, class := range []string{"STANDARD_IA", "ONEZONE_IA", "GLACIER", "DEEP_ARCHIVE", "GLACIER_IR"} {
		f.Class = cargoconfig.StorageClass(class)
		n.add(f)
	}
	lines := n.lines()
	require.Len(t, lines, maxPriceNotes+1)
	assert.Equal(t, "and 2 more from the table", lines[maxPriceNotes])
}
