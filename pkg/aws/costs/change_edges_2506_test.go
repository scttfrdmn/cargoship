package costs

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestCostChange_SaysAllOrNoneOnlyOfAllOrNone pins an edge of CostChange's
// reductions (#2519's review). To the nearest tenth, a reduction of 99.96%
// printed "(100.0% reduction)", as if the projection cost nothing, and one
// of 0.04% "(0.0% reduction)", as if there were none. A lower bound of
// 99.99999999% printed "(at least 100.0% reduction)" too, since RoundDown
// ignores a figure's last bits. A reduction short of all is at most 99.9%,
// rounded the way that doesn't overclaim, and one under a tenth of a
// percent is given to its first significant digit. Elsewhere the rounding
// is as it was.
func TestCostChange_SaysAllOrNoneOnlyOfAllOrNone(t *testing.T) {
	for _, tt := range []struct {
		name               string
		current, projected float64
		bound              bool
		want               string
	}{
		{"all", 1, 0, false, "(100.0% reduction)"},
		{"all but 0.04%", 1, 0.0004, false, "(99.9% reduction)"},
		{"all but 0.05%", 1, 0.0005, false, "(99.9% reduction)"},
		{"all but 0.051%", 1, 0.00051, false, "(99.9% reduction)"},
		{"all but a trillionth", 1, 1e-12, false, "(99.9% reduction)"},
		{"half", 1, 0.5, false, "(50.0% reduction)"},
		{"0.06%", 1, 0.9994, false, "(0.1% reduction)"},
		{"0.05%, a little under", 1, 0.9995, false, "(0.05% reduction)"},
		{"0.04%", 1, 0.9996, false, "(0.04% reduction)"},
		{"0.0096%", 1, 0.999904, false, "(0.01% reduction)"},
		{"0.004%", 1, 0.99996, false, "(0.004% reduction)"},

		{"a bound, all", 1, 0, true, "(at least 100.0% reduction)"},
		{"a bound, all but 0.04%", 1, 0.0004, true, "(at least 99.9% reduction)"},
		{"a bound, all but a trillionth", 1, 1e-12, true, "(at least 99.9% reduction)"},
		{"a bound, 0.1%", 1, 0.999, true, "(at least 0.1% reduction)"},
		{"a bound, 0.09%", 1, 0.9991, true, "(at least 0.09% reduction)"},
		{"a bound, 0.04%", 1, 0.9996, true, "(at least 0.04% reduction)"},
		{"a bound, 0.0096%", 1, 0.999904, true, "(at least 0.009% reduction)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, increase := CostChange(tt.current, tt.projected, tt.bound)
			assert.Equal(t, tt.want, got)
			assert.False(t, increase)
		})
	}
}
