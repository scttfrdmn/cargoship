package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/config"
)

// #1391 PR 3: the config file's cost_control.pricing reaches every cost
// manager, and every cost output shows list, net and savings. Budgets are
// enforced on net.

// edpConfig is a config file with a 10% EDP.
const edpConfig = "cost_control:\n  pricing:\n    discounts:\n      - name: EDP\n        percent: 10\n"

// offlineConfig is a config file in us-east-1. It set
// cost_control.pricing.use_aws_pricing_api: false too, to turn the AWS Price
// List off, but the CLI never read that key (it is cargoship-cost's), and
// since #3171 it is refused.
const offlineConfig = "aws:\n  region: us-east-1\n"

// TestContractPricing_ReachesEveryCostManager: the budget gate's manager, the
// spend readers' and `cost estimate`'s all price net of the file's discount.
// Each was built from DefaultAWSConfig alone, so the discount reached none.
func TestContractPricing_ReachesEveryCostManager(t *testing.T) {
	unparseableConfigHome(t, edpConfig)
	ctx := context.Background()

	s, err := config.LoadFileSettings("")
	require.NoError(t, err, "cost_control.pricing.discounts is read")
	assert.Equal(t, []cargoconfig.Discount{{Name: "EDP", Percent: 10}}, s.Pricing.Discounts)

	gate, err := loadCostManagerAt(ctx, "")
	require.NoError(t, err)
	reader, err := loadCostManagerWithRegion(ctx, "us-east-1")
	require.NoError(t, err)
	awsCfg, cc, err := loadAWSConfigForCost(ctx, "us-east-1")
	require.NoError(t, err)
	estimator, err := cost.NewManager(&cc.CostControl, awsCfg, nil)
	require.NoError(t, err)

	for name, m := range map[string]*cost.Manager{"budget gate": gate, "spend reader": reader, "cost estimate": estimator} {
		est, err := m.EstimateOperationCost(ctx, "upload", 1024, 0, cargoconfig.StorageClassStandard, "us-east-1")
		require.NoError(t, err, name)
		assert.InDelta(t, 0.9*est.TotalCostListNet.ListCost, est.TotalCost, 1e-9, "%s: net is 10%% off list", name)
		assert.Equal(t, []string{"EDP"}, est.DiscountsApplied, name)
	}
}

// TestEnforceBudgetCaps_OnNet: the gate enforces the budget on the net cost. A
// budget between an upload's net and list cost lets it through with the
// file's discount, and refuses it without one.
func TestEnforceBudgetCaps_OnNet(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name, cfg string
		refused   bool
	}{
		{"discounted", edpConfig, false},
		{"list", "aws:\n  region: us-east-1\n", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			unparseableConfigHome(t, tt.cfg)
			mgr, err := loadCostManager(ctx)
			require.NoError(t, err)
			// 1 TB of STANDARD is $23.60 a month at list, $21.24 net of
			// 10%: what a lifetime window charges a new upload (#1475).
			require.NoError(t, mgr.SetProjectBudget("p", 22.5, 0, 0.8, 0.75))
			_, err = mgr.UpdateProjectBudget("p", cost.BudgetLimitsUpdate{Window: &cost.WindowSpec{Type: cost.WindowLifetime}})
			require.NoError(t, err)
			err = enforceAndRelease(ctx, io.Discard, mgr, "p", cargoconfig.StorageClassStandard, "us-east-1", budgetLoad{sizeGB: 1024})
			var exceeded *cost.BudgetExceededError
			assert.Equal(t, tt.refused, errors.As(err, &exceeded), "%v", err)
		})
	}
}

// TestEstimate_NetOfTheContract: estimate prices net of the file's discount,
// with each total's list price and the discount's name in the JSON and text.
func TestEstimate_NetOfTheContract(t *testing.T) {
	unparseableConfigHome(t, "aws:\n  region: us-east-1\n")
	listOut, err := runEstimateCmd(t, "--format", "json", "--offline-pricing", "--region", "us-east-1")
	require.NoError(t, err)
	var list estimateJSON
	require.NoError(t, json.Unmarshal([]byte(listOut), &list), listOut)

	unparseableConfigHome(t, edpConfig)
	out, err := runEstimateCmd(t, "--format", "json", "--offline-pricing", "--region", "us-east-1")
	require.NoError(t, err)
	var got struct {
		Estimate struct {
			TotalMonthlyCost        float64                      `json:"total_monthly_cost"`
			TotalMonthlyCostListNet pricingpkg.Amount            `json:"total_monthly_cost_list_net"`
			TotalUploadCostListNet  pricingpkg.Amount            `json:"total_upload_cost_list_net"`
			StorageCostsListNet     map[string]pricingpkg.Amount `json:"storage_costs_list_net"`
			DiscountsApplied        []string                     `json:"discounts_applied"`
		} `json:"cost_estimate"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	e := got.Estimate
	assert.InDelta(t, 0.9*list.Estimate.TotalMonthlyCost, e.TotalMonthlyCost, 1e-15)
	assert.InDelta(t, list.Estimate.TotalMonthlyCost, e.TotalMonthlyCostListNet.ListCost, 1e-15)
	assert.InDelta(t, e.TotalMonthlyCost, e.TotalMonthlyCostListNet.NetCost, 1e-15)
	assert.Positive(t, e.TotalUploadCostListNet.Savings)
	assert.Contains(t, e.StorageCostsListNet, "deep_archive")
	assert.Equal(t, []string{"EDP"}, e.DiscountsApplied)

	text, err := runEstimateCmd(t, "--offline-pricing", "--region", "us-east-1")
	require.NoError(t, err)
	for _, want := range []string{"Monthly Net", "Monthly List", "Savings", "Discounts applied: EDP", "budgets are enforced on net"} {
		assert.Contains(t, text, want)
	}
}

// TestEstimate_NoContractTextUnchanged: without contract pricing the text
// keeps its columns.
func TestEstimate_NoContractTextUnchanged(t *testing.T) {
	unparseableConfigHome(t, "aws:\n  region: us-east-1\n")
	text, err := runEstimateCmd(t, "--offline-pricing", "--region", "us-east-1")
	require.NoError(t, err)
	assert.Contains(t, text, "Monthly Cost")
	assert.NotContains(t, text, "Monthly List")
	assert.NotContains(t, text, "Discounts applied")
}

// seedDiscountedStore writes a store holding a $10-list, $8-net record for p1
// and a $5 one for p2, and p1's budget. The records are dated an hour back,
// but no earlier than the start of today in the clock's zone, so they fall
// in the current day, week and month that `cost --period` counts from
// (#3214: in a month's first hour they fell in the month before).
func seedDiscountedStore(t *testing.T) {
	t.Helper()
	clock := time.Now()
	now := clock.Add(-time.Hour)
	if today := time.Date(clock.Year(), clock.Month(), clock.Day(), 0, 0, 0, 0, clock.Location()); now.Before(today) {
		now = today
	}
	state := cost.LedgerState{
		Version: cost.StoreVersion,
		ProjectBudgets: map[string]cargoconfig.ProjectBudget{
			"p1": {ProjectID: "p1", MaxBudget: 100, AlertThreshold: 0.8},
		},
		Records: []cost.CostRecord{
			{ProjectID: "p1", Cost: 8, OriginalCost: 10, DiscountApplied: 2, Discounts: []string{"EDP"}, SizeGB: 1,
				Currency: "USD", Timestamp: now, JobID: "j1", FileName: "f1", Operation: "upload", Service: "s3", Region: "us-east-1", StorageClass: "STANDARD"},
			{ProjectID: "p2", Cost: 5, OriginalCost: 5, SizeGB: 1,
				Currency: "USD", Timestamp: now, JobID: "j2", FileName: "f2", Operation: "upload", Service: "s3", Region: "us-east-1", StorageClass: "GLACIER"},
		},
	}
	doc, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(os.Getenv("CARGOSHIP_BUDGET_STORE"), doc, 0o600))
}

// TestCostProject_ListNet: `cost project` shows the net total with its list
// and savings, and no longer takes the savings off the net a second time
// ("Effective Cost: $6" for an $8 net, $10 list record).
func TestCostProject_ListNet(t *testing.T) {
	unparseableConfigHome(t, offlineConfig)
	seedDiscountedStore(t)

	text, err := runRootOut(t, "cost", "project", "p1")
	require.NoError(t, err)
	assert.Contains(t, text, "Total Cost:       $8.0000 USD net (list $10.0000, savings $2.0000)")
	assert.Contains(t, text, "List Cost:        $10.0000 USD")
	assert.Contains(t, text, "Discounts applied: EDP")
	assert.Contains(t, text, "STANDARD                  $8.0000 (100.0%) net (list $10.0000, savings $2.0000)")
	assert.NotContains(t, text, "$6.0000")
	assert.NotContains(t, text, "Effective Cost")

	out, err := runRootOut(t, "cost", "project", "p1", "--json")
	require.NoError(t, err)
	var s cost.ProjectSummary
	require.NoError(t, json.Unmarshal([]byte(out), &s), out)
	assert.Equal(t, pricingpkg.NewAmount(10, 8), s.TotalCostListNet)
	assert.Equal(t, 8.0, s.TotalCost)
	assert.Equal(t, []string{"EDP"}, s.DiscountsApplied)

	out, err = runRootOut(t, "cost", "project", "p1", "--json", "--period", "month")
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &m), out)
	assert.Equal(t, map[string]any{"list_cost": 10.0, "net_cost": 8.0, "savings": 2.0}, m["period_cost_list_net"])
	assert.Equal(t, map[string]any{"list_cost": 10.0, "net_cost": 8.0, "savings": 2.0}, m["total_cost_list_net"])
}

// TestCostProjects_ListNet: `cost projects` gives each project's list, net and
// savings, and the total across them.
func TestCostProjects_ListNet(t *testing.T) {
	unparseableConfigHome(t, offlineConfig)
	seedDiscountedStore(t)

	out, err := runRootOut(t, "cost", "projects", "--json")
	require.NoError(t, err)
	var got struct {
		Projects []string                     `json:"projects"`
		ByID     map[string]pricingpkg.Amount `json:"projects_list_net"`
		Total    pricingpkg.Amount            `json:"total_list_net"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.Equal(t, []string{"p1", "p2"}, got.Projects)
	assert.Equal(t, pricingpkg.NewAmount(10, 8), got.ByID["p1"])
	assert.Equal(t, pricingpkg.NewAmount(5, 5), got.ByID["p2"])
	assert.Equal(t, pricingpkg.NewAmount(15, 13), got.Total)

	text, err := runRootOut(t, "cost", "projects")
	require.NoError(t, err)
	assert.Contains(t, text, "Total Cost: $8.0000 net (list $10.0000, savings $2.0000)")
	assert.Contains(t, text, "Total Cost: $5.0000 net (list $5.0000, savings $0.0000)")
	assert.Contains(t, text, "All projects: $13.0000 net (list $15.0000, savings $2.0000)")
}

// TestCostReport_ListNet: `cost report` gives the period's list, net and
// savings, in total and per line.
func TestCostReport_ListNet(t *testing.T) {
	unparseableConfigHome(t, offlineConfig)
	seedDiscountedStore(t)

	out, err := runRootOut(t, "cost", "report", "--period", "month", "--json")
	require.NoError(t, err)
	var s cost.CostSummary
	require.NoError(t, json.Unmarshal([]byte(out), &s), out)
	if s.TotalCost == 0 {
		t.Skip("the records are an hour old: at the very start of a month they fall in the last one")
	}
	assert.Equal(t, 13.0, s.TotalCost)
	assert.Equal(t, 2.0, s.TotalSavings)
	assert.Equal(t, pricingpkg.NewAmount(15, 13), s.TotalCostListNet)
	assert.Equal(t, pricingpkg.NewAmount(10, 8), s.ByStorageClassListNet["STANDARD"])
	assert.Equal(t, pricingpkg.NewAmount(10, 8), s.ByProjectListNet["p1"])
	assert.Equal(t, pricingpkg.NewAmount(15, 13), s.ByRegionListNet["us-east-1"])
	assert.Equal(t, []string{"EDP"}, s.DiscountsApplied)

	text, err := runRootOut(t, "cost", "report", "--period", "month")
	require.NoError(t, err)
	assert.Contains(t, text, "Total Cost:       $13.00 USD net (list $15.00, savings $2.00)")
	assert.Contains(t, text, "us-east-1            $13.00 net (list $15.00, savings $2.00)")
}

// TestBudgetStatus_ListNet: `budget status` gives the spend it enforces, net,
// with the list and savings.
func TestBudgetStatus_ListNet(t *testing.T) {
	unparseableConfigHome(t, offlineConfig)
	seedDiscountedStore(t)

	text, err := runRootOut(t, "budget", "status", "p1")
	require.NoError(t, err)
	assert.Contains(t, text, "Current Spending:  $8.00 net (list $10.00, savings $2.00)")

	out, err := runRootOut(t, "budget", "status", "p1", "--json")
	require.NoError(t, err)
	var st cost.BudgetStatus
	require.NoError(t, json.Unmarshal([]byte(out), &st), out)
	assert.Equal(t, 8.0, st.CurrentSpend)
	assert.Equal(t, pricingpkg.NewAmount(10, 8), st.CurrentSpendListNet)
}

// TestCostEstimate_ListNet: `cost estimate` shows each line net, with its list
// and savings, and names the discount.
func TestCostEstimate_ListNet(t *testing.T) {
	unparseableConfigHome(t, edpConfig)

	out, err := runRootOut(t, "cost", "estimate", "--size", "1TB", "--storage-class", "STANDARD", "--region", "us-east-1", "--json")
	require.NoError(t, err)
	var est cost.CostEstimate
	require.NoError(t, json.Unmarshal([]byte(out), &est), out)
	assert.InDelta(t, 0.9*est.TotalCostListNet.ListCost, est.TotalCost, 1e-9)
	assert.Equal(t, est.TotalCost, est.Discounts.DiscountedCost)
	assert.Equal(t, est.TotalCostListNet.ListCost, est.Discounts.OriginalCost)
	assert.Equal(t, []string{"EDP"}, est.DiscountsApplied)

	text, err := runRootOut(t, "cost", "estimate", "--size", "1TB", "--storage-class", "STANDARD", "--region", "us-east-1")
	require.NoError(t, err)
	for _, want := range []string{"Storage Cost:     $21.1968/month net (list $23.5520, savings $2.3552)", "Contract Pricing",
		"Discounts applied: EDP", "Budgets are enforced on net prices"} {
		assert.Contains(t, text, want)
	}
}

// runRootOut is runRoot returning what the command printed on stdout.
func runRootOut(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() {
		root := NewRootCmd(io.Discard)
		root.SetArgs(args)
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		err = root.Execute()
	})
	return out, err
}

// TestContractPricing_BadValueStopsEveryCommand: a discount CargoShip can't
// use stops the run with exit 2, as an unparseable file does (#1349).
func TestContractPricing_BadValueStopsEveryCommand(t *testing.T) {
	unparseableConfigHome(t, "cost_control:\n  pricing:\n    discounts:\n      - name: EDP\n        percent: 150\n")
	_, err := runRootOut(t, "budget", "status", "p1")
	require.Error(t, err)
	assert.Equal(t, 2, ExitCode(err))
	assert.Contains(t, err.Error(), "cost_control.pricing.discounts[0] (EDP): percent must be at least 0 and below 100, not 150")
}

// TestLegacyPricingKeys_Refused: the old discount keys, which nothing read,
// were named on each run with what replaces them. Since #3171 they are
// refused, exit 2, saying what cost_control.pricing takes.
func TestLegacyPricingKeys_Refused(t *testing.T) {
	path := unparseableConfigHome(t, "cost_control:\n  pricing:\n    global_discount: 0.15\n")
	_, err := runRootOut(t, "budget", "status", "p1")
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), path)
	assert.Contains(t, err.Error(), "cost_control.pricing.global_discount (line 3) is not a key CargoShip reads: "+
		"cost_control.pricing takes discounts, price_overrides, egress_waiver")
}

// TestPriceSourceSummary_Overrides: a price override is the user's, not a
// live price; the Prices line says so.
func TestPriceSourceSummary_Overrides(t *testing.T) {
	s := pricingfallback.Sources{}
	s.Set(pricingfallback.ComponentStorage, "STANDARD", pricingfallback.SourceTable)
	s.Set(pricingfallback.ComponentStorage, "DEEP_ARCHIVE", pricingfallback.SourceCustom)
	got := priceSourceSummary(s)
	assert.True(t, strings.HasPrefix(got, "CargoShip's built-in table"), got)
	assert.True(t, strings.HasSuffix(got, "; 1 from your cost_control.pricing.price_overrides"), got)

	only := pricingfallback.Sources{}
	only.Set(pricingfallback.ComponentStorage, "DEEP_ARCHIVE", pricingfallback.SourceCustom)
	assert.Equal(t, "your cost_control.pricing.price_overrides", priceSourceSummary(only))
}
