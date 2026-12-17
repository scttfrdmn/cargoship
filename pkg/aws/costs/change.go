package costs

import (
	"fmt"
	"math"
)

// CostChange says how a projected cost compares with the current one, for a
// line that shows the projection (#2488). note is "(N.N% reduction)" when the
// projection is lower and the current cost is above zero, "(+$X.XX, an
// increase)" when the projection is higher, or "(an increase of under
// $0.01)" when it is higher by under half a cent. It is "" when they are the
// same, when the projection is lower but the current cost isn't above zero
// (0 against -1), and when either isn't a finite number: a reduction is a
// percentage only of a cost above zero. A percentage taken of either was
// "-Inf%" for a current cost of nothing, and a negative "reduction" for a
// higher projection. increase says the projection is higher.
//
// bound says the current cost is the least it can be and the projection the
// most (#2469). The reduction is then the least it can be, "(at least N.N%
// reduction)", rounded down, and an increase the most, "(at most $X.XX
// more)", rounded up to a cent at least: the projection may cost less than
// the current cost. A bound to the nearest could be over the least or under
// the most it bounds.
func CostChange(current, projected float64, bound bool) (note string, increase bool) {
	if !finite(current) || !finite(projected) {
		return "", false
	}
	// The two are summed in different orders, so the same cost may differ
	// in its last bits: by a billionth of it, but never by a millionth of a
	// dollar, which at $10M would hide an increase of a cent (#2502's
	// round-2 review).
	if math.Abs(projected-current) <= lastBits(current, 1e-6) {
		return "", false
	}
	more := projected - current
	switch {
	case more > 0 && bound:
		return fmt.Sprintf("(at most $%.2f more)", RoundUp(more, 100)), true
	case more > 0:
		if cents := fmt.Sprintf("%.2f", more); cents != "0.00" {
			return "(+$" + cents + ", an increase)", true
		}
		return "(an increase of under $0.01)", true
	case current > 0 && bound:
		return fmt.Sprintf("(at least %.1f%% reduction)", RoundDown(100*(1-projected/current), 10)), false
	case current > 0:
		return fmt.Sprintf("(%.1f%% reduction)", 100*(1-projected/current)), false
	}
	return "", false
}

// RoundDown is x rounded down to a multiple of 1/scale: 100 for a cent, 10
// for a tenth of a percent, 1 for a whole day. A lower bound printed so is
// still one; to the nearest it could be over the least it bounds, in
// CargoShip's favour (#2502's review). x's last bits are ignored, as
// CostChange ignores them: a sum that is 7.4 to float64's rounding isn't
// 7.3. They are a billionth of x, but never a millionth of the unit: a
// billionth of $10M is a cent, and turned the rounding round (#2502's
// round-2 review).
func RoundDown(x, scale float64) float64 {
	q := x * scale
	return notNegativeZero(math.Floor(q+lastBits(q, 1e-6)) / scale)
}

// RoundUp is x rounded up to a multiple of 1/scale, for an upper bound, as
// RoundDown is for a lower one.
func RoundUp(x, scale float64) float64 {
	q := x * scale
	return notNegativeZero(math.Ceil(q-lastBits(q, 1e-6)) / scale)
}

// lastBits is how far x may be from a figure summed in another order and
// still be taken for it: a billionth of x, but never more than most.
func lastBits(x, most float64) float64 {
	return math.Min(1e-9*math.Max(1, math.Abs(x)), most)
}

// Dollars is x to the cent as "$X.XX", or "-$X.XX" when it is under
// nothing by a cent or more: Go prints "$-0.00" for a figure under nothing
// by less (#2502's review).
func Dollars(x float64) string {
	s := fmt.Sprintf("%.2f", math.Abs(x))
	if x < 0 && s != "0.00" {
		return "-$" + s
	}
	return "$" + s
}

func finite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

// notNegativeZero is x, with -0 as 0, which prints as "-0.00".
func notNegativeZero(x float64) float64 {
	if x == 0 {
		return 0
	}
	return x
}
