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
		{"a projection over today's cost", 1, 1.5, "Potential savings:     $-0.50/mo (+$0.50, an increase)\n", "reduction"},
		{"a projection where nothing is paid now", 0, 0.25, "Potential savings:     $-0.25/mo (+$0.25, an increase)\n", "reduction"},
		{"nothing either way", 0, 0, "Potential savings:     $0.00/mo\n", "("},
		{"a projection under today's cost", 9, 4.5, "Potential savings:     $4.50/mo (50.0% reduction)\n", "increase"},
		// #2469: a projection that is the most S3 can bill the chunks.
		{"a bound over today's cost", 1, 1.5, "Potential savings:     at least $-0.50/mo (at most $0.50 more)\n", "an increase"},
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
