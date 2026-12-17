package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// analysis2488 is an analysis, at list prices, whose monitoring fees and
// monthly totals are the ones given, today's and projected. Its savings are
// as the analyzer works them out (calculateSavings).
func analysis2488(curMon, projMon, curTotal, projTotal float64) *costs.S3AnalysisResult {
	at := func(x float64) pricingpkg.Amount { return pricingpkg.NewAmount(x, x) }
	savings := &costs.SavingsAnalysis{
		MonthlySavings: curTotal - projTotal, MonthlySavingsListNet: at(curTotal - projTotal),
		AnnualSavings: 12 * (curTotal - projTotal), AnnualSavingsListNet: at(12 * (curTotal - projTotal)),
	}
	if curTotal > 0 {
		savings.SavingsPercentage = (curTotal - projTotal) / curTotal * 100
	}
	if savings.MonthlySavings > 0 {
		savings.PaybackPeriodDays = 0.5 / savings.MonthlySavings * 30
	}
	return &costs.S3AnalysisResult{
		BucketName:  "b",
		Region:      "us-east-1",
		Provider:    costs.ProviderAWS,
		BucketStats: &s3pkg.BucketStats{ObjectCount: 1000, TotalSize: 1 << 30},
		CurrentCosts: &costs.CurrentCostBreakdown{
			StorageCost: 1, StorageCostListNet: at(1),
			MonitoringFees: curMon, MonitoringFeesListNet: at(curMon),
			TotalMonthlyCost: curTotal, TotalMonthlyCostListNet: at(curTotal),
			TotalAnnualCost: 12 * curTotal, TotalAnnualCostListNet: at(12 * curTotal),
		},
		ProjectedCosts: &costs.ProjectedCostBreakdown{
			StorageCost: 1, StorageCostListNet: at(1),
			MonitoringFees: projMon, MonitoringFeesListNet: at(projMon),
			TotalMonthlyCost: projTotal, TotalMonthlyCostListNet: at(projTotal),
		},
		Savings:       savings,
		MigrationCost: &costs.MigrationCostEstimate{TotalCost: 0.5, TotalCostListNet: at(0.5)},
		PriceSources:  pricingfallback.Sources{pricingfallback.ComponentStorage: {"STANDARD": pricingfallback.SourceLive}},
	}
}

// lineOf is the line of out that holds marker.
func lineOf(t *testing.T, out, marker string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, marker) {
			return line
		}
	}
	t.Fatalf("no line with %q in:\n%s", marker, out)
	return ""
}

// TestAnalyzeTable_SaysAnIncreaseIsOne pins #2488. analyze's projected
// monitoring fee was printed with "(N% reduction!)", N = 1 - projected /
// today's: "-Inf%" when the bucket pays no fee today, and a negative
// "reduction" when the projection is higher. The monthly savings did the
// same, and a total that saves nothing paid back in "0.0 hours (IMMEDIATE
// ROI!)". A reduction is a percentage only of a figure above zero that the
// projection is under; a higher projection is an increase; and a figure of
// nothing has no percentage.
func TestAnalyzeTable_SaysAnIncreaseIsOne(t *testing.T) {
	for _, tc := range []struct {
		name            string
		curMon, projMon float64
		want, notWant   []string
	}{
		{"a fee projected where none is paid now", 0, 0.02,
			[]string{"(+$0.02, an increase)"}, []string{"Inf", "reduction"}},
		{"a fee projected over today's", 0.01, 0.03,
			[]string{"(+$0.02, an increase)"}, []string{"reduction"}},
		{"a fee projected under today's", 0.10, 0.05,
			[]string{"(50.0% reduction)"}, []string{"increase"}},
		{"no fee projected, one paid now", 0.10, 0,
			[]string{"(100.0% reduction)"}, []string{"increase"}},
		{"no fee either way", 0, 0,
			nil, []string{"(", "reduction", "increase"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, outputAnalysisTable(&buf, analysis2488(tc.curMon, tc.projMon, 2, 1), true, false))
			line := lineOf(t, buf.String(), "├─ Monitoring fees:")
			for _, w := range tc.want {
				assert.Contains(t, line, w)
			}
			for _, w := range tc.notWant {
				assert.NotContains(t, line, w)
			}
		})
	}

	// #2502's review: a saving under nothing is "-$X.XX", not "$-X.XX",
	// and one under a cent "$0.00", not "$-0.00"; the annual savings say an
	// increase is one, as the monthly do.
	for _, tc := range []struct {
		name                string
		curTotal, projTotal float64
		want, notWant       []string
		annual              string
		payback             string
	}{
		{"a projection over today's cost", 1, 1.5,
			[]string{"Monthly Savings:  -$0.50 (+$0.50, an increase)"}, []string{"reduction"},
			"Annual Savings:   -$6.00 (+$6.00, an increase)", "none: the monthly savings above aren't positive"},
		{"a projection over today's cost by under a cent", 1, 1.004,
			[]string{"Monthly Savings:  $0.00 (an increase of under $0.01)"}, []string{"reduction", "$-"},
			"Annual Savings:   -$0.05 (+$0.05, an increase)", "none: the monthly savings above aren't positive"},
		{"a projection where nothing is paid now", 0, 0.25,
			[]string{"(+$0.25, an increase)"}, []string{"reduction", "Inf", "NaN"},
			"Annual Savings:   -$3.00 (+$3.00, an increase)", "none: the monthly savings above aren't positive"},
		{"nothing either way", 0, 0,
			nil, []string{"(", "reduction", "increase"}, "Annual Savings:   $0.00", "none: the monthly savings above aren't positive"},
		{"a projection under today's cost", 10, 9,
			[]string{"$1.00 (10.0% reduction)"}, []string{"increase"}, "Annual Savings:   $12.00", "15 days"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, outputAnalysisTable(&buf, analysis2488(0, 0, tc.curTotal, tc.projTotal), true, false))
			out := buf.String()
			line := lineOf(t, out, "Monthly Savings")
			for _, w := range tc.want {
				assert.Contains(t, line, w)
			}
			for _, w := range tc.notWant {
				assert.NotContains(t, line, w)
			}
			annual := lineOf(t, out, "Annual Savings")
			assert.Contains(t, annual, tc.annual)
			assert.NotContains(t, annual, "$-")
			if !strings.Contains(tc.annual, "(") {
				assert.NotContains(t, annual, "(", "a saving's percentage is the monthly line's")
			}
			payback := lineOf(t, out, "Payback Period")
			assert.Contains(t, payback, tc.payback)
			assert.NotContains(t, payback, "IMMEDIATE ROI", "a migration that saves nothing doesn't pay back")
		})
	}
}

// TestAnalyzeTable_ABoundsNotes: with the projection a bound, the most S3
// can bill the chunks (#2469), a reduction is the least it can be, an
// increase the most, and the payback the longest (#2488). Before, the
// reduction and the payback were stated as the figures themselves.
func TestAnalyzeTable_ABoundsNotes(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		curMon, projMon, curTotal, projTotal  float64
		monitoring, savings, payback, notWant string
	}{
		{"lower", 0.10, 0.05, 10, 9,
			"(at least 50.0% reduction)", "at least $1.00 (at least 10.0% reduction)", "at most 15 days", "increase"},
		{"higher", 0.01, 0.03, 1, 1.5,
			"(at most $0.02 more)", "at least -$0.50 (at most $0.50 more)",
			"not known: the least the monthly savings can be isn't positive", "an increase"},
		// #2502's review: a lower bound rounds down and an upper one up. To
		// the nearest, these were 7.5%, $9.19, 91.9%, 1.6 months, 21 days
		// and 17.1 hours.
		{"rounded", 1, 0.9254, 10, 0.814,
			"(at least 7.4% reduction)", "at least $9.18 (at least 91.8% reduction)", "at most 2 days", "increase"},
		{"rounded months", 0, 0, 10, 9.69,
			"", "at least $0.31 (at least 3.1% reduction)", "at most 1.7 months", "increase"},
		{"rounded days", 0, 0, 10, 9.3,
			"", "at least $0.70 (at least 7.0% reduction)", "at most 22 days", "increase"},
		{"rounded hours", 0, 0, 30, 9,
			"", "at least $21.00 (at least 70.0% reduction)", "at most 17.2 hours", "increase"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := analysis2488(tc.curMon, tc.projMon, tc.curTotal, tc.projTotal)
			r.ProjectedCosts.PerObjectAtMost = true
			var buf bytes.Buffer
			require.NoError(t, outputAnalysisTable(&buf, r, true, false))
			out := buf.String()
			assert.Contains(t, lineOf(t, out, "├─ Monitoring fees:"), tc.monitoring)
			assert.Contains(t, lineOf(t, out, "Monthly Savings"), tc.savings)
			assert.Contains(t, lineOf(t, out, "Payback Period"), tc.payback)
			for _, marker := range []string{"├─ Monitoring fees:", "Monthly Savings"} {
				assert.NotContains(t, lineOf(t, out, marker), tc.notWant)
			}
		})
	}
}

// TestAnalyzeTable_ABoundsBreakdown pins #2502's review: with a side a
// bound (#2469), the savings breakdown's figures are the least they can
// be, as the recommendations say, rounded down. They read "$9.00/month"
// where a recommendation read "at least $9.00/month".
func TestAnalyzeTable_ABoundsBreakdown(t *testing.T) {
	for bound, want := range map[bool][]string{
		false: {"Monitoring fees:      $9.00/month", "Minimum size penalty: $1.29/month", "Request costs:        $1.15/month"},
		// #2502's round-2 review: each line, not the monitoring fees alone.
		true: {"Monitoring fees:      at least $8.99/month", "Minimum size penalty: at least $1.28/month", "Request costs:        at least $1.14/month"},
	} {
		r := analysis2488(10, 1.004, 20, 11.004)
		r.Savings.MonitoringFeeSavings, r.Savings.MinimumSizeSavings, r.Savings.RequestCostSavings = 8.996, 1.286, 1.146
		r.ProjectedCosts.PerObjectAtMost = bound
		var buf bytes.Buffer
		require.NoError(t, outputAnalysisTable(&buf, r, true, false))
		for _, w := range want {
			assert.Contains(t, buf.String(), w, "bound %v", bound)
		}
	}
}

// TestAnalyzeTable_RoundsItsBoundsTheWayTheyErr pins #2502's round-2
// review, I3. With the current costs the least they can be, or the
// projection the most (#2469), analyze rounded those figures to the nearest
// cent, as the dashboard no longer did: the docs example's projection of
// $114.3544 printed as $114.35 beside its "At most:" line, and a reader
// working $123.53 - $114.35 got $9.18 where the savings said "at least
// $9.17". A lower bound rounds down and an upper one up, with its list
// price, and the savings beside them add up.
func TestAnalyzeTable_RoundsItsBoundsTheWayTheyErr(t *testing.T) {
	at := func(x float64) pricingpkg.Amount { return pricingpkg.NewAmount(x, x) }
	bounds := func(bound bool) *costs.S3AnalysisResult {
		r := analysis2488(7.506, 0.7546, 123.536, 114.354412)
		cur, proj := r.CurrentCosts, r.ProjectedCosts
		cur.StorageCost, cur.StorageCostListNet = 114.896, at(114.896)
		cur.TotalAnnualCost, cur.TotalAnnualCostListNet = 1482.436, at(1482.436)
		proj.StorageCost, proj.StorageCostListNet = 113.604412, at(113.604412)
		cur.PerObjectAtLeast, proj.PerObjectAtMost = bound, bound
		return r
	}
	for _, tc := range []struct {
		bound bool
		want  []string
	}{
		{true, []string{
			"Storage Cost:         $114.89\n", "Monitoring Fees:      $7.50 ", "Total Monthly Cost:  $123.53\n", "Annual Cost: $1482.43\n",
			"Projected Monthly Cost: $114.36\n", "├─ Storage:            $113.61\n", "├─ Monitoring fees:    $0.76 ",
		}},
		// Not bounds: to the nearest.
		{false, []string{
			"Storage Cost:         $114.90\n", "Monitoring Fees:      $7.51 ", "Total Monthly Cost:  $123.54\n", "Annual Cost: $1482.44\n",
			"Projected Monthly Cost: $114.35\n", "├─ Storage:            $113.60\n", "├─ Monitoring fees:    $0.75 ",
		}},
	} {
		var buf bytes.Buffer
		require.NoError(t, outputAnalysisTable(&buf, bounds(tc.bound), true, false))
		for _, w := range tc.want {
			assert.Contains(t, buf.String(), w, "bound %v", tc.bound)
		}
	}

	// With contract pricing the list price rounds as the net does, and the
	// savings beside them are their difference.
	r := bounds(true)
	r.ProjectedCosts.TotalMonthlyCostListNet = pricingpkg.NewAmount(124.304, 114.354412)
	var buf bytes.Buffer
	require.NoError(t, outputAnalysisTable(&buf, r, true, true))
	assert.Contains(t, lineOf(t, buf.String(), "Projected Monthly Cost"), "$114.36 net (list $124.31, savings $9.95)")
}

// TestAnalyzeTable_RoundsTheContractSavingsAsABound pins #2502's round-3
// review, N1. With contract pricing a bound's list price and net were each
// rounded and the savings beside them were their difference, which adds up
// but in about half the cases is on the wrong side of the savings' own
// bound: "$0.80 net (list $0.87, savings $0.07)" where the contract saves at
// least $0.069993. The net and the savings are each rounded the way the
// bound errs, and the list is their sum.
func TestAnalyzeTable_RoundsTheContractSavingsAsABound(t *testing.T) {
	r := analysis2488(0, 0, 20, 11.554)
	cur, proj := r.CurrentCosts, r.ProjectedCosts
	cur.StorageCostListNet = pricingpkg.NewAmount(0.874923, 0.80493)
	proj.TotalMonthlyCost, proj.TotalMonthlyCostListNet = 114.354412, pricingpkg.NewAmount(124.355, 114.354412)
	cur.PerObjectAtLeast, proj.PerObjectAtMost = true, true
	var buf bytes.Buffer
	require.NoError(t, outputAnalysisTable(&buf, r, true, true))
	out := buf.String()
	assert.Contains(t, lineOf(t, out, "Storage Cost:"), "$0.80 net (list $0.86, savings $0.06)")
	assert.Contains(t, lineOf(t, out, "Projected Monthly Cost"), "$114.36 net (list $124.37, savings $10.01)")
}

// TestAnalyzeTable_RoundsTheSavingsDown pins #2502's round-2 review: with a
// side a bound, the savings at list prices and the annual savings are the
// least they can be, rounded down, as the monthly savings are. Only the
// monthly figure had a case where down and nearest differ.
func TestAnalyzeTable_RoundsTheSavingsDown(t *testing.T) {
	r := analysis2488(0, 0, 20, 11.554)
	r.ProjectedCosts.PerObjectAtMost = true
	r.Savings.MonthlySavings, r.Savings.MonthlySavingsListNet = 8.446, pricingpkg.NewAmount(9.186, 8.446)
	r.Savings.AnnualSavings, r.Savings.AnnualSavingsListNet = 110.236, pricingpkg.NewAmount(120.236, 110.236)
	var buf bytes.Buffer
	require.NoError(t, outputAnalysisTable(&buf, r, true, true))
	out := buf.String()
	assert.Contains(t, lineOf(t, out, "Monthly Savings"), "at least $8.44 net ($9.18 at list prices)")
	assert.Contains(t, lineOf(t, out, "Annual Savings"), "at least $110.23 net ($120.23 at list prices)")
}

// TestAnalyzeTable_SaysACustomProvidersPaybackIsNotKnown pins #2502's
// review: CargoShip has no rates for a custom provider, so its costs are
// $0 for want of them, and a payback isn't known. It was "none: the
// monthly savings above aren't positive", from prices that are missing.
func TestAnalyzeTable_SaysACustomProvidersPaybackIsNotKnown(t *testing.T) {
	r := analysis2488(0, 0, 0, 0)
	r.Provider, r.ProviderRates, r.PriceSources = costs.ProviderCustom, "Custom S3-compatible provider: CargoShip has no rates for it", nil
	var buf bytes.Buffer
	require.NoError(t, outputAnalysisTable(&buf, r, true, false))
	payback := lineOf(t, buf.String(), "Payback Period")
	assert.Contains(t, payback, "not known: CargoShip has no rates for this provider")
	assert.NotContains(t, payback, "none")
}
