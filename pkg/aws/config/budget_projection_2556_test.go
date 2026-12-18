package config

import (
	"fmt"
	"testing"
	"time"
)

// TestBudgetPeriod_WillExceedBudgetOnlyOverTheCap pins #2556's review (L3)
// in a budget period's projection: the spend so far carried at its daily
// rate to the period's end, against the period's budget. Go may fuse that
// multiplication into the sum, so a projection of exactly the budget read
// over it on arm64, or on amd64. June 2024 has 30 days: on June 6, 5 have
// passed and 24 remain.
func TestBudgetPeriod_WillExceedBudgetOnlyOverTheCap(t *testing.T) {
	for _, tc := range []struct {
		spend, budget float64
		day           int
		arch          string
		want          bool
	}{
		{0.05, 0.29, 6, "arm64", false},
		{0.10, 0.58, 6, "arm64", false},
		{0.20, 1.45, 5, "arm64", false},
		{0.01, 0.29, 2, "amd64", false},
		{0.02, 0.29, 3, "amd64", false},
		{0.10, 0.57, 6, "", true},
	} {
		name := fmt.Sprintf("$%.2f on June %d, a budget of $%.2f", tc.spend, tc.day, tc.budget)
		if tc.arch != "" {
			name += ": over on " + tc.arch
		}
		t.Run(name, func(t *testing.T) {
			p := BudgetPeriod{Type: BudgetPeriodMonthly, MaxBudget: tc.budget}
			over, projected, err := p.WillExceedBudget(tc.spend, time.Date(2024, 6, tc.day, 12, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatal(err)
			}
			if want := tc.spend * 29 / float64(tc.day-1); projected < want-1e-12 || projected > want+1e-12 {
				t.Fatalf("projected %.17g, want %.17g", projected, want)
			}
			if over != tc.want {
				t.Errorf("WillExceedBudget = %v, want %v: projected %.17g, budget %.17g", over, tc.want, projected, tc.budget)
			}
		})
	}
}
