package costs

import (
	"fmt"
	"math"
)

// CostChange says how a projected cost compares with the current one, for a
// line that shows the projection (#2488). note is "(N.N% reduction)" when the
// projection is lower and the current cost is above zero, "(+$X.XX, an
// increase)" when the projection is higher, and "" when they are the same or
// both nothing: a reduction is a percentage only of a cost above zero. A
// percentage taken of either was "-Inf%" for a current cost of nothing, and a
// negative "reduction" for a higher projection. increase says the projection
// is higher.
//
// bound says the current cost is the least it can be and the projection the
// most (#2469). The reduction is then the least it can be, "(at least N.N%
// reduction)", and an increase the most, "(at most $X.XX more)": the
// projection may cost less than the current cost.
func CostChange(current, projected float64, bound bool) (note string, increase bool) {
	// The two are summed in different orders, so the same cost may differ
	// in its last bits.
	if math.Abs(projected-current) <= 1e-9*math.Max(1, math.Abs(current)) {
		return "", false
	}
	switch more := projected - current; {
	case more > 0:
		cents := fmt.Sprintf("%.2f", more)
		switch {
		case bound && cents == "0.00":
			return "(at most under $0.01 more)", true
		case bound:
			return "(at most $" + cents + " more)", true
		case cents == "0.00":
			return "(an increase of under $0.01)", true
		}
		return "(+$" + cents + ", an increase)", true
	case current > 0:
		pct := fmt.Sprintf("%.1f%% reduction", 100*(1-projected/current))
		if bound {
			return "(at least " + pct + ")", false
		}
		return "(" + pct + ")", false
	}
	return "", false
}
