package cost

import (
	"encoding/json"
	"log/slog"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// assertFiniteTrends fails for each CostTrends field that is NaN or ±Inf.
func assertFiniteTrends(t *testing.T, tr CostTrends) {
	t.Helper()
	v := reflect.ValueOf(tr)
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i).Float()
		assert.False(t, math.IsNaN(f) || math.IsInf(f, 0), "trends.%s is %v", v.Type().Field(i).Name, f)
	}
}

// TestReport_RatiosAreFinite pins #1608 (1): CostPerGB was totalCost /
// totalSize with no guard, so a period whose records all stored 0 bytes (a
// direct upload of empty files records request cost with 0 bytes) had a
// cost_per_gb of +Inf, and `cost report --json` failed with "json:
// unsupported value: +Inf". Each ratio is set only when its denominator is
// above 0, and every trend is finite.
func TestReport_RatiosAreFinite(t *testing.T) {
	r := NewCostReporter(&config.CostReportingConfig{Enabled: true}, nil, nil, slog.Default())
	r.RecordCost(CostRecord{Operation: "upload", Service: "s3", Region: "us-east-1",
		Cost: 0.000005, SizeGB: 0, Currency: "USD", ProjectID: "p1608"})

	reports := map[string]func() (*CostSummary, error){
		"report":         func() (*CostSummary, error) { return r.GenerateReport(t.Context(), "today") },
		"project report": func() (*CostSummary, error) { return r.GenerateProjectReport(t.Context(), "p1608", "today") },
	}
	for name, generate := range reports {
		t.Run(name, func(t *testing.T) {
			s, err := generate()
			require.NoError(t, err)
			assertFiniteTrends(t, s.Trends)
			assert.Zero(t, s.Trends.CostPerGB, "no bytes stored: no cost per GB")
			assert.InDelta(t, 0.000005, s.Trends.CostPerOperation, 1e-12)
			_, err = json.Marshal(s)
			require.NoError(t, err, "the report must encode as JSON")
		})
	}

	// And with no record at all, calculateTrends is all zero.
	assert.Equal(t, CostTrends{}, r.calculateTrends(nil, time.Now(), time.Now()))
}

// TestReport_GrowthRateIsInDateOrder pins #1608 (2): growth_rate split the
// daily costs into a first and a second half in Go's randomized map order, so
// the same two days ($1, then $3) gave -66.67 on one run and 200 on the next.
// It now splits them in date order.
func TestReport_GrowthRateIsInDateOrder(t *testing.T) {
	// A Thursday, so "week" (from Sunday) holds the four days before it.
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	cases := []struct {
		name  string
		costs []float64 // one day each, ending yesterday
		want  float64
	}{
		{"two days, rising", []float64{1, 3}, 200},
		{"two days, falling", []float64{3, 1}, -100.0 * 2 / 3},
		{"four days", []float64{1, 1, 3, 3}, 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewCostReporter(&config.CostReportingConfig{Enabled: true}, nil, nil, slog.Default())
			r.clock = func() time.Time { return now }
			for i, c := range tc.costs {
				day := now.AddDate(0, 0, -(len(tc.costs) - i))
				r.RecordCost(CostRecord{Timestamp: day, Operation: "upload", Service: "s3", Region: "us-east-1",
					Cost: c, SizeGB: 1, Currency: "USD", ProjectID: "p1608"})
			}
			for run := 0; run < 50; run++ {
				s, err := r.GenerateReport(t.Context(), "week")
				require.NoError(t, err)
				require.Len(t, s.DailyCosts, len(tc.costs))
				require.InDelta(t, tc.want, s.Trends.GrowthRate, 1e-9, "run %d", run)
			}
		})
	}
}
