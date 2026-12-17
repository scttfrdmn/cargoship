package costs

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestCostChange: a reduction is a percentage only of a cost above zero that
// the projection is under; a higher projection is an increase; the same
// cost, or nothing either way, has no note (#2488).
func TestCostChange(t *testing.T) {
	tenth, fifth := 0.1, 0.2 // variables, so their sum is float64's, 0.30000000000000004
	for _, tc := range []struct {
		name               string
		current, projected float64
		note               string
		increase           bool
	}{
		{"lower", 0.10, 0.05, "(50.0% reduction)", false},
		{"to nothing", 0.10, 0, "(100.0% reduction)", false},
		{"higher", 0.01, 0.03, "(+$0.02, an increase)", true},
		{"from nothing", 0, 0.02, "(+$0.02, an increase)", true},
		{"higher by under a cent", 1, 1.004, "(an increase of under $0.01)", true},
		{"higher by a cent", 1, 1.006, "(+$0.01, an increase)", true},
		// #2502's round-2 review: a tolerance relative to the cost swallowed
		// this at $10M, where the savings print "-$0.01".
		{"higher by under a cent, of $10M", 10_000_000, 10_000_000.009, "(+$0.01, an increase)", true},
		// Not a bound: to the nearest.
		{"lower by 7.46%", 100, 92.54, "(7.5% reduction)", false},
		{"the same", 2, 2, "", false},
		{"the same, summed in another order", tenth + fifth, 0.3, "", false},
		{"nothing either way", 0, 0, "", false},
		{"under nothing", 0, -1, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			note, increase := CostChange(tc.current, tc.projected, false)
			assert.Equal(t, tc.note, note)
			assert.Equal(t, tc.increase, increase)
		})
	}
	note, _ := CostChange(0, math.SmallestNonzeroFloat64, false)
	assert.NotContains(t, note, "Inf", "no percentage is taken of nothing")
}

// TestCostChange_OfABound: with the current cost the least it can be and the
// projection the most (#2469), a reduction is the least it can be and an
// increase the most: the projection may cost less than today (#2488).
func TestCostChange_OfABound(t *testing.T) {
	tenth, fifth := 0.1, 0.2
	for _, tc := range []struct {
		name               string
		current, projected float64
		note               string
		increase           bool
	}{
		{"lower", 0.10, 0.05, "(at least 50.0% reduction)", false},
		{"higher", 0.01, 0.03, "(at most $0.02 more)", true},
		{"from nothing", 0, 0.02, "(at most $0.02 more)", true},
		// #2502's review: a lower bound rounds down and an upper one up,
		// as a bound to the nearest could be over the least or under the
		// most it bounds; but not for the last bits of a sum.
		{"higher by under a cent", 1, 1.004, "(at most $0.01 more)", true},
		{"higher by a cent and a half", 1, 1.0149, "(at most $0.02 more)", true},
		{"higher by 30 cents, summed", 1, 1 + tenth + fifth, "(at most $0.30 more)", true},
		{"lower by 7.46%", 100, 92.54, "(at least 7.4% reduction)", false},
		{"lower by 99.95%", 5000, 2.5, "(at least 99.9% reduction)", false},
		{"lower by 7.4%, summed", 100, 92.6, "(at least 7.4% reduction)", false},
		{"the same", 2, 2, "", false},
		{"nothing either way", 0, 0, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			note, increase := CostChange(tc.current, tc.projected, true)
			assert.Equal(t, tc.note, note)
			assert.Equal(t, tc.increase, increase)
			assert.NotContains(t, note, "an increase", "a bound on an increase isn't one")
		})
	}
}

// TestCostChange_OfNotANumber: a figure that isn't a number, or is
// infinite, has no note: "(NaN% reduction)" and "(+$+Inf, an increase)"
// were (#2502's review).
func TestCostChange_OfNotANumber(t *testing.T) {
	for _, tc := range [][2]float64{{1, math.NaN()}, {math.NaN(), 1}, {1, math.Inf(1)}, {math.Inf(1), 1}, {1, math.Inf(-1)}} {
		for _, bound := range []bool{false, true} {
			note, increase := CostChange(tc[0], tc[1], bound)
			assert.Empty(t, note, "CostChange(%v, %v, %v)", tc[0], tc[1], bound)
			assert.False(t, increase, "CostChange(%v, %v, %v)", tc[0], tc[1], bound)
		}
	}
}

// TestRoundBound: a lower bound rounds down and an upper one up, to the
// cent or tenth asked for, but not for the last bits of a sum (#2502's
// review).
func TestRoundBound(t *testing.T) {
	tenth, fifth, share := 0.1, 0.2, 0.926 // variables, so each sum is float64's
	for _, tc := range []struct {
		name     string
		x, scale float64
		down, up string
		digits   int
	}{
		{"cents", 9.186, 100, "9.18", "9.19", 2},
		{"a cent and a half", 0.0149, 100, "0.01", "0.02", 2},
		{"whole cents, summed", tenth + fifth, 100, "0.30", "0.30", 2},
		{"tenths", 99.95, 10, "99.9", "100.0", 1},
		{"tenths, summed", 100 * (1 - share), 10, "7.4", "7.4", 1},
		{"under nothing", -0.004, 100, "-0.01", "0.00", 2},
		{"whole days", 1.2, 1, "1", "2", 0},
		// #2502's round-2 review: a tolerance relative to the figure was a
		// whole cent at $10M, and turned the rounding round.
		{"$10M", 10_000_000, 100, "10000000.00", "10000000.00", 2},
		{"$50M", 50_000_000, 100, "50000000.00", "50000000.00", 2},
		{"just under $50M", 49_999_999.97, 100, "49999999.97", "49999999.97", 2},
		{"a cent under $10M", 9_999_999.99, 100, "9999999.99", "9999999.99", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.down, fmt.Sprintf("%.*f", tc.digits, RoundDown(tc.x, tc.scale)))
			assert.Equal(t, tc.up, fmt.Sprintf("%.*f", tc.digits, RoundUp(tc.x, tc.scale)))
		})
	}
}

// TestDollars: a figure under nothing is "-$X.XX", and one that rounds to
// no cents is "$0.00": Go printed "$-0.00" (#2502's review).
func TestDollars(t *testing.T) {
	for x, want := range map[float64]string{1.5: "$1.50", -6: "-$6.00", -0.004: "$0.00", 0.004: "$0.00", 0: "$0.00", -0.006: "-$0.01"} {
		assert.Equal(t, want, Dollars(x), "Dollars(%v)", x)
	}
}
