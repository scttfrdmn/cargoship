package costs

import (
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
	for _, tc := range []struct {
		name               string
		current, projected float64
		note               string
		increase           bool
	}{
		{"lower", 0.10, 0.05, "(at least 50.0% reduction)", false},
		{"higher", 0.01, 0.03, "(at most $0.02 more)", true},
		{"from nothing", 0, 0.02, "(at most $0.02 more)", true},
		{"higher by under a cent", 1, 1.004, "(at most under $0.01 more)", true},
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
