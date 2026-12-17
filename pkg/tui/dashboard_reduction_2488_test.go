package tui

import (
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// TestRenderAnalyze_SaysAnIncreaseIsOne pins #2488 in the dashboard: its
// potential savings were printed as "$-0.50/mo" when the projection costs
// more, with nothing to say so. As analyze does, a higher projection is an
// increase, a lower one a reduction of a cost above zero, and a cost of
// nothing has no percentage.
func TestRenderAnalyze_SaysAnIncreaseIsOne(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cur, proj     float64
		want, notWant string
	}{
		{"a projection over today's cost", 1, 1.5, "Potential savings:     -$0.50/mo (+$0.50, an increase)\n", "reduction"},
		{"a projection where nothing is paid now", 0, 0.25, "Potential savings:     -$0.25/mo (+$0.25, an increase)\n", "reduction"},
		{"nothing either way", 0, 0, "Potential savings:     $0.00/mo\n", "("},
		{"a projection under today's cost", 9, 4.5, "Potential savings:     $4.50/mo (50.0% reduction)\n", "increase"},
		// #2502's review: "$-0.00" for a saving under nothing by under a cent.
		{"a projection over today's cost by under a cent", 1, 1.004, "Potential savings:     $0.00/mo (an increase of under $0.01)\n", "$-"},
		// #2469: a projection that is the most S3 can bill the chunks.
		{"a bound over today's cost", 1, 1.5, "Potential savings:     at least -$0.50/mo (at most $0.50 more)\n", "an increase"},
		{"a bound under today's cost", 9, 4.5, "Potential savings:     at least $4.50/mo (at least 50.0% reduction)\n", "increase"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := analyzeView(t, &AnalyzeResult{
				CurrentMonthly: tc.cur, CurrentMonthlyListNet: pricing.NewAmount(tc.cur, tc.cur),
				ProjectedMonthly: tc.proj, ProjectedMonthlyListNet: pricing.NewAmount(tc.proj, tc.proj),
				ProjectedAtMost: strings.HasPrefix(tc.name, "a bound"),
				Savings:         tc.cur - tc.proj, Prices: "live, from the AWS Price List",
			})
			if !strings.Contains(out, tc.want) {
				t.Errorf("Analyze view lacks %q:\n%s", tc.want, out)
			}
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "Potential savings") && strings.Contains(line, tc.notWant) {
					t.Errorf("its savings line says %q: %s", tc.notWant, line)
				}
			}
		})
	}
}

// TestRenderAnalyze_RoundsABoundAgainstCargoShip pins #2502's review: a
// bound printed to the nearest cent or tenth could be over the least or
// under the most it bounds, in CargoShip's favour. The current cost, the
// least it can be, rounds down; the projection, the most, up; and the
// savings and reduction down. They were $9.19, $4.50 and 51.0%.
func TestRenderAnalyze_RoundsABoundAgainstCargoShip(t *testing.T) {
	cur, proj := 9.186, 4.504
	out := analyzeView(t, &AnalyzeResult{
		CurrentMonthly: cur, CurrentMonthlyListNet: pricing.NewAmount(cur, cur),
		ProjectedMonthly: proj, ProjectedMonthlyListNet: pricing.NewAmount(proj, proj),
		CurrentAtLeast: true, ProjectedAtMost: true,
		Savings: cur - proj, Prices: "live, from the AWS Price List",
	})
	for _, want := range []string{
		"Current cost:          at least $9.18/mo\n",
		"Projected (CargoShip): at most $4.51/mo\n",
		"Potential savings:     at least $4.68/mo (at least 50.9% reduction)\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Analyze view lacks %q:\n%s", want, out)
		}
	}
}

// TestRenderAnalyze_RoundsAListPriceAsItsNet pins #2502's round-2 review:
// with contract pricing, a bound's list price rounds the way its net does,
// and the savings beside them are their difference, so the note adds up. To
// the nearest, the savings were $0.82 beside $9.99 and $9.18.
func TestRenderAnalyze_RoundsAListPriceAsItsNet(t *testing.T) {
	out := analyzeView(t, &AnalyzeResult{
		CurrentMonthly: 9.181, CurrentMonthlyListNet: pricing.NewAmount(9.999, 9.181),
		ProjectedMonthly: 4.504, ProjectedMonthlyListNet: pricing.NewAmount(4.904, 4.504),
		CurrentAtLeast: true, ProjectedAtMost: true, ShowListNet: true,
		Savings: 4.677, Prices: "live, from the AWS Price List",
	})
	for _, want := range []string{
		"Current cost:          at least $9.18/mo net (list $9.99, savings $0.81)\n",
		"Projected (CargoShip): at most $4.51/mo net (list $4.91, savings $0.40)\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Analyze view lacks %q:\n%s", want, out)
		}
	}
}

// TestRenderAnalyze_RoundsTheContractSavingsAsABound pins #2502's round-3
// review, N1: the savings beside a bound's list price and net are rounded
// the way the bound errs, and the list is the net and the savings. As the
// rounded list less the rounded net they were "savings $0.07" where the
// contract saves at least $0.069993.
func TestRenderAnalyze_RoundsTheContractSavingsAsABound(t *testing.T) {
	out := analyzeView(t, &AnalyzeResult{
		CurrentMonthly: 0.80493, CurrentMonthlyListNet: pricing.NewAmount(0.874923, 0.80493),
		ProjectedMonthly: 114.354412, ProjectedMonthlyListNet: pricing.NewAmount(124.355, 114.354412),
		CurrentAtLeast: true, ProjectedAtMost: true, ShowListNet: true,
		Prices: "live, from the AWS Price List",
	})
	for _, want := range []string{
		"Current cost:          at least $0.80/mo net (list $0.86, savings $0.06)\n",
		"Projected (CargoShip): at most $114.36/mo net (list $124.37, savings $10.01)\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Analyze view lacks %q:\n%s", want, out)
		}
	}
}
