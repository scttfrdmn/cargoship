package pricingfallback

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestMonitoredObjectsOf pins #2444: INTELLIGENT_TIERING's monitoring fee is
// charged on each object of 128 KiB or more, which the objects' sizes tell,
// where their average doesn't: 1,000 of 4 KB beside 10 of 10 MB average
// about 103 KB, which MonitoringCost charges none of.
func TestMonitoredObjectsOf(t *testing.T) {
	mixed := make([]int64, 0, 1010)
	for range 1000 {
		mixed = append(mixed, 4000)
	}
	for range 10 {
		mixed = append(mixed, 10_000_000)
	}
	for _, tc := range []struct {
		name  string
		sizes []int64
		want  int64
	}{
		{"none", nil, 0},
		{"just under", []int64{IntelligentTieringMonitoredBytes - 1}, 0},
		{"at the threshold", []int64{IntelligentTieringMonitoredBytes}, 1},
		{"mixed", mixed, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, MonitoredObjectsOf(tc.sizes...))
		})
	}
	var total int64
	for _, s := range mixed {
		total += s
	}
	assert.Zero(t, MonitoringCost("INTELLIGENT_TIERING", len(mixed), float64(total)/float64(len(mixed))/1024),
		"the average rule charges the mix nothing")
}
