package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// analyzeView renders the Analyze view of result.
func analyzeView(t *testing.T, result *AnalyzeResult) string {
	t.Helper()
	d := NewDashboard(context.Background(), nil, fakeInventory{}, fakeAnalyzer{result: result}, fakeFleet{}, "s3://b/p", DashboardAnalyze, time.Second, nil)
	d.Update(d.analyze()())
	return d.renderAnalyze()
}

// TestRenderAnalyze_ListNetAndPrices: the view gives the costs net of the
// contract pricing, with the list price and savings, the discounts, and where
// the prices came from: in the view, since stderr would garble the TUI (#1397).
func TestRenderAnalyze_ListNetAndPrices(t *testing.T) {
	out := analyzeView(t, &AnalyzeResult{
		Objects: 100, Bytes: 2 << 20,
		CurrentMonthly: 9, CurrentMonthlyListNet: pricing.NewAmount(10, 9),
		ProjectedMonthly: 4.5, ProjectedMonthlyListNet: pricing.NewAmount(5, 4.5),
		Savings: 4.5, ShowListNet: true,
		DiscountsApplied: []string{"EDP"},
		Prices:           "live, from the AWS Price List, and 1 from CargoShip's built-in table (verified 2026-12-03, 0 days old)",
		PriceNotes:       []string{"INTELLIGENT_TIERING monitoring: CargoShip doesn't read this price from the AWS Price List (CargoShip's built-in table)"},
	})
	for _, want := range []string{
		"Current cost:          $9.00/mo net (list $10.00, savings $1.00)",
		"Projected (CargoShip): $4.50/mo net (list $5.00, savings $0.50)",
		"Potential savings:     $4.50/mo",
		"Discounts applied:     EDP",
		"Prices:                live, from the AWS Price List, and 1 from CargoShip's built-in table",
		"INTELLIGENT_TIERING monitoring: CargoShip doesn't read this price",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Analyze view lacks %q:\n%s", want, out)
		}
	}
}

// TestRenderAnalyze_NoContract: without contract pricing the costs are
// plain, and there's no discounts line.
func TestRenderAnalyze_NoContract(t *testing.T) {
	out := analyzeView(t, &AnalyzeResult{
		CurrentMonthly: 3, CurrentMonthlyListNet: pricing.NewAmount(3, 3),
		ProjectedMonthly: 1, ProjectedMonthlyListNet: pricing.NewAmount(1, 1),
		Savings: 2, Prices: "live, from the AWS Price List",
	})
	if strings.Contains(out, " net (list") || strings.Contains(out, "Discounts applied") {
		t.Errorf("list notes without contract pricing:\n%s", out)
	}
	if !strings.Contains(out, "Current cost:          $3.00/mo\n") || !strings.Contains(out, "Prices:                live, from the AWS Price List") {
		t.Errorf("Analyze view:\n%s", out)
	}
}

// TestRenderAnalyze_SaysWhichSideIsABound: a side billed at a bound says so,
// and the saving is then the least it can be (#2469).
func TestRenderAnalyze_SaysWhichSideIsABound(t *testing.T) {
	for _, tc := range []struct {
		name        string
		least, most bool
		want        []string
	}{
		{"exact", false, false, []string{"Current cost:          $3.00/mo\n", "Projected (CargoShip): $1.00/mo\n", "Potential savings:     $2.00/mo"}},
		{"the chunks at their most", false, true, []string{"Current cost:          $3.00/mo\n",
			"Projected (CargoShip): at most $1.00/mo\n", "Potential savings:     at least $2.00/mo"}},
		{"the bucket at its least", true, false, []string{"Current cost:          at least $3.00/mo\n",
			"Projected (CargoShip): $1.00/mo\n", "Potential savings:     at least $2.00/mo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := analyzeView(t, &AnalyzeResult{
				CurrentMonthly: 3, CurrentMonthlyListNet: pricing.NewAmount(3, 3),
				ProjectedMonthly: 1, ProjectedMonthlyListNet: pricing.NewAmount(1, 1),
				Savings: 2, CurrentAtLeast: tc.least, ProjectedAtMost: tc.most,
			})
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("Analyze view lacks %q:\n%s", want, out)
				}
			}
		})
	}
}
