package costs

import (
	"fmt"
	"math"
	"strconv"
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
// higher projection. increase says the projection is higher. A reduction
// is "100.0%" only of a projection of nothing, and never "0.0%" (see
// reduction).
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
		return "(at least " + reduction(100*(1-projected/current), projected <= 0, true) + "% reduction)", false
	case current > 0:
		return "(" + reduction(100*(1-projected/current), projected <= 0, false) + "% reduction)", false
	}
	return "", false
}

// reduction is a reduction of r percent, r above 0, for CostChange's note:
// to a tenth, rounded down for a lower bound and to the nearest otherwise.
// It is "100.0" only when all says the projection costs nothing, and never
// "0.0": to the nearest, 99.96% was "100.0" and 0.04% "0.0", as if the
// projection cost nothing or saved nothing, and RoundDown, which ignores a
// figure's last bits, took a lower bound of 99.99999999% to "100.0" (#2519's
// review). A reduction short of all is at most "99.9", and one that would
// read "0.0" is given to its first significant digit, rounded as the tenths
// are: under 0.05% to the nearest, or under 0.1% rounded down (#2519's
// review, N4).
func reduction(r float64, all, down bool) string {
	tenths := fmt.Sprintf("%.1f", r)
	if down {
		tenths = fmt.Sprintf("%.1f", RoundDown(r, 10))
	}
	switch {
	case tenths == "100.0" && !all:
		return "99.9"
	case tenths == "0.0":
		scale := math.Pow(10, math.Ceil(-math.Log10(r)))
		digit := math.Round(r*scale) / scale
		if down {
			digit = RoundDown(r, scale)
		}
		return strconv.FormatFloat(digit, 'f', -1, 64)
	}
	return tenths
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

// Saves says x, a saving worked as one cost less another, is one: above the
// billionth of a dollar the two may differ by for being summed in different
// orders (lastBits). Go may fuse a multiplication into the subtraction
// that follows it, so two costs worked out alike can differ in their last
// bits: on arm64 a LIST saving of no requests was 6e-22, and printed (#2537).
func Saves(x float64) bool { return x > lastBits(0, 1e-6) }

// Saving is x, a saving, as Dollars gives it, but a saving under half a
// cent, which reads "$0.00", is "under $0.01", as CostChange words an
// increase under a cent (#2537). bound says x is the least it can be: it is
// then "at least $X.XX", rounded down, and a least under a cent says only
// that it is "at least a fraction of a cent". A saving of nothing, or under
// nothing, is Dollars', with "at least " for a bound.
func Saving(x float64, bound bool) string {
	switch {
	case !Saves(x) && bound:
		return "at least " + Dollars(RoundDown(x, 100))
	case !Saves(x):
		return Dollars(x)
	case bound && RoundDown(x, 100) == 0:
		return "at least a fraction of a cent"
	case bound:
		return "at least " + Dollars(RoundDown(x, 100))
	case Dollars(x) == "$0.00":
		return "under $0.01"
	}
	return Dollars(x)
}

func finite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

// notNegativeZero is x, with -0 as 0, which prints as "-0.00".
func notNegativeZero(x float64) float64 {
	if x == 0 {
		return 0
	}
	return x
}
