package cmd

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestCostEstimate_TheUploadIsPaidOnce pins #2546: `cost estimate` gave its
// total, a month of storage and monitoring and the upload's requests and
// transfer, as "Total Cost: $X/month". 1 GiB in 1,048,576 objects in
// STANDARD read "$5.2659/month", where its storage is $0.0230 a month and
// the $5.2429 of PUTs is paid once. It gives the month apart from the
// upload, and the first month, the two together, and --json gives both.
func TestCostEstimate_TheUploadIsPaidOnce(t *testing.T) {
	const offlineEDP = "aws:\n  region: us-east-1\ncost_control:\n  pricing:\n    use_aws_pricing_api: false\n" +
		"    discounts:\n      - name: EDP\n        percent: 10\n"
	for _, tc := range []struct {
		name, config, size, objects, class string
		// monitored says the class charges a monitoring fee on the objects.
		monitored, contract bool
	}{
		{"a million objects of 1 KiB in STANDARD", offlineConfig, "1GB", "1048576", "STANDARD", false, false},
		{"a million objects of 1 MiB in INTELLIGENT_TIERING", offlineConfig, "1TB", "1048576", "INTELLIGENT_TIERING", true, false},
		{"the objects assumed, in GLACIER", offlineConfig, "10GB", "", "GLACIER", false, false},
		{"with contract pricing", offlineEDP, "1GB", "1048576", "STANDARD_IA", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unparseableConfigHome(t, tc.config)
			args := []string{"cost", "estimate", "--size", tc.size, "--storage-class", tc.class, "--region", "us-east-1"}
			if tc.objects != "" {
				args = append(args, "--objects", tc.objects)
			}

			out, err := runRootOut(t, append(args, "--json")...)
			require.NoError(t, err)
			var e cost.CostEstimate
			require.NoError(t, json.Unmarshal([]byte(out), &e), out)
			require.Positive(t, e.RequestCost)
			assert.Equal(t, tc.monitored, e.MonitoringCostListNet.NetCost > 0, "the monitoring fee")
			assert.InDelta(t, e.StorageCost+e.MonitoringCostListNet.NetCost, e.MonthlyCost, 1e-12,
				"a month is the storage and the monitoring fee, without the requests")
			assert.InDelta(t, e.RequestCost+e.DataTransferCost, e.OneTimeCost, 1e-12, "the upload's requests are paid once")
			assert.InDelta(t, e.MonthlyCost+e.OneTimeCost, e.TotalCost, 1e-12, "the total is still the first month's")
			assert.InDelta(t, e.MonthlyCost, e.MonthlyCostListNet.NetCost, 1e-12)
			assert.InDelta(t, e.OneTimeCost, e.OneTimeCostListNet.NetCost, 1e-12)
			if tc.contract {
				assert.Positive(t, e.MonthlyCostListNet.Savings)
				assert.Positive(t, e.OneTimeCostListNet.Savings)
			}

			text, err := runRootOut(t, args...)
			require.NoError(t, err)
			note := func(list, savings float64) string {
				if !tc.contract {
					return ""
				}
				return fmt.Sprintf(" net (list $%.4f, savings $%.4f)", list, savings)
			}
			for _, want := range []string{
				fmt.Sprintf("   Request Cost:     $%.4f one-time%s\n", e.RequestCost, note(e.RequestCostListNet.ListCost, e.RequestCostListNet.Savings)),
				fmt.Sprintf("   Data Transfer:    $%.4f one-time%s\n", e.DataTransferCost, note(e.DataTransferCostListNet.ListCost, e.DataTransferCostListNet.Savings)),
				fmt.Sprintf("   Monthly Cost:     $%.4f/month%s\n", e.MonthlyCost, note(e.MonthlyCostListNet.ListCost, e.MonthlyCostListNet.Savings)),
				fmt.Sprintf("   One-Time Cost:    $%.4f%s\n", e.OneTimeCost, note(e.OneTimeCostListNet.ListCost, e.OneTimeCostListNet.Savings)),
				fmt.Sprintf("   First Month:      $%.4f%s\n", e.TotalCost, note(e.TotalCostListNet.ListCost, e.TotalCostListNet.Savings)),
			} {
				assert.Contains(t, text, want)
			}
			assert.NotContains(t, text, fmt.Sprintf("$%.4f/month", e.TotalCost), "the upload's requests aren't a cost a month")
			assert.NotContains(t, text, "Total Cost:")
			assert.NotContains(t, text, "Monthly Cost Breakdown")
			if tc.contract {
				assert.Contains(t, text, "Contract Pricing, First Month")
				assert.Contains(t, text, fmt.Sprintf("   Net Cost:         $%.4f\n", e.TotalCostListNet.NetCost))
				assert.Contains(t, text, "Budgets are enforced on net prices: the budget gate charges the storage to the end of the budget's window, and the requests once.")
				assert.NotContains(t, text, "what budgets are enforced on")
			}
		})
	}
}
