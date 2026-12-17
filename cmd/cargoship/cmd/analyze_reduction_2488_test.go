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

	for _, tc := range []struct {
		name                string
		curTotal, projTotal float64
		want, notWant       []string
		payback             string
	}{
		{"a projection over today's cost", 1, 1.5,
			[]string{"$-0.50 (+$0.50, an increase)"}, []string{"reduction"}, "none: the monthly savings above aren't positive"},
		{"a projection where nothing is paid now", 0, 0.25,
			[]string{"(+$0.25, an increase)"}, []string{"reduction", "Inf", "NaN"}, "none: the monthly savings above aren't positive"},
		{"nothing either way", 0, 0,
			nil, []string{"(", "reduction", "increase"}, "none: the monthly savings above aren't positive"},
		{"a projection under today's cost", 10, 9,
			[]string{"$1.00 (10.0% reduction)"}, []string{"increase"}, "15 days"},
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
			"(at most $0.02 more)", "at least $-0.50 (at most $0.50 more)",
			"not known: the least the monthly savings can be isn't positive", "an increase"},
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
