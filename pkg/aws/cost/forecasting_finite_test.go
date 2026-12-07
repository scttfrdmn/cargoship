package cost

import (
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// forecastTestNow is the clock of engineWithDays: a fixed instant at midday
// UTC, so a test's history doesn't depend on when, or in what time zone, it
// runs (#1780).
var forecastTestNow = time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)

// engineWithDays returns a forecast engine on the clock forecastTestNow,
// holding one record per entry of costs, costs[i] recorded len(costs)-1-i
// calendar days before it. With sameDay, every record is on its day.
func engineWithDays(t *testing.T, costs []float64, sameDay bool) *ForecastEngine {
	t.Helper()
	return engineWithDaysAt(t, forecastTestNow, costs, sameDay)
}

// engineWithDaysAt is engineWithDays on the clock now.
func engineWithDaysAt(t *testing.T, now time.Time, costs []float64, sameDay bool) *ForecastEngine {
	t.Helper()
	r := NewCostReporter(&config.CostReportingConfig{Enabled: true}, nil, nil, slog.Default())
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	for i, c := range costs {
		ts := now.AddDate(0, 0, -(len(costs) - 1 - i))
		if sameDay {
			// Spread from the start of now's day to now. A minute apart back
			// from now crossed midnight in the first minutes of a day (#1780).
			ts = midnight.Add(now.Sub(midnight) * time.Duration(i) / time.Duration(len(costs)))
		}
		r.RecordCost(CostRecord{Timestamp: ts, Operation: "upload", Service: "s3", Region: "us-east-1",
			SizeGB: 0.1, Cost: c, Currency: "USD", ProjectID: "p1364"})
	}
	fe := NewForecastEngine(r)
	fe.now = func() time.Time { return now }
	return fe
}

// TestEngineWithDays_OneDayIsOneDay pins #1780: the one-day history was its
// records a minute apart back from time.Now(), so a run in the first minutes
// after midnight put them on two days, and "two records, one day" failed. CI
// ran it at 00:01:53 UTC.
func TestEngineWithDays_OneDayIsOneDay(t *testing.T) {
	for _, now := range []time.Time{
		time.Date(2026, time.December, 7, 0, 0, 0, 0, time.UTC),
		time.Date(2026, time.December, 7, 0, 1, 53, 0, time.UTC),
		forecastTestNow,
		time.Date(2026, time.December, 7, 23, 59, 59, 0, time.UTC),
	} {
		fe := engineWithDaysAt(t, now, []float64{10, 5, 1}, true)
		days, _ := fe.calendarSeries(fe.reporter.costs)
		assert.Equal(t, []string{now.Format("2006-01-02")}, days, "at %v", now)
		for _, r := range fe.reporter.costs {
			assert.False(t, r.Timestamp.After(now), "at %v, a record at %v is after the clock", now, r.Timestamp)
		}
	}
}

// TestForecasting_ShortHistoriesEncodeAsJSON pins #1364: `cost burnrate P
// --json` failed with "json: unsupported value: NaN" for a project with one
// record. The burn-rate trend divided by a zero-length x-range; the linear
// forecast's standard error divided by zero residual degrees of freedom for two
// days; and a zero average rate made the trend strength 0/0. Every result of
// the burn-rate, forecast and exhaustion paths must now encode as JSON.
func TestForecasting_ShortHistoriesEncodeAsJSON(t *testing.T) {
	// #1780: also on a clock just after midnight, where the one-day history
	// fell on two days.
	for _, now := range []time.Time{forecastTestNow, time.Date(2026, time.December, 7, 0, 1, 53, 0, time.UTC)} {
		t.Run(now.Format("15:04:05"), func(t *testing.T) { shortHistoriesEncodeAsJSON(t, now) })
	}
}

// shortHistoriesEncodeAsJSON is TestForecasting_ShortHistoriesEncodeAsJSON on
// the clock now.
func shortHistoriesEncodeAsJSON(t *testing.T, now time.Time) {
	for _, tc := range []struct {
		name      string
		costs     []float64
		sameDay   bool
		forecasts bool // at least two days: the forecast models run
	}{
		{"one record", []float64{10}, false, false},
		{"two records, one day", []float64{10, 5}, true, false},
		{"two records, two days", []float64{10, 10}, false, true},
		{"two days, rising", []float64{10, 20}, false, true},
		{"two days, no cost", []float64{0, 0}, false, true},
		{"three days, no cost", []float64{0, 0, 0}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fe := engineWithDaysAt(t, now, tc.costs, tc.sameDay)

			burn, err := fe.AnalyzeBurnRate("p1364", 30)
			require.NoError(t, err)
			_, err = json.Marshal(burn)
			require.NoError(t, err, "the burn-rate analysis must encode as JSON: %+v", burn)

			for _, model := range []ForecastModel{ForecastModelLinear, ForecastModelExponential, ForecastModelMovingAverage, ForecastModelEnsemble} {
				f, err := fe.GenerateForecast("p1364", model, 90)
				if !tc.forecasts {
					assert.ErrorContains(t, err, "insufficient historical data", "%s needs two days", model)
					continue
				}
				require.NoError(t, err, "%s", model)
				_, err = json.Marshal(f)
				require.NoError(t, err, "the %s forecast must encode as JSON: %+v", model, f)
			}

			x, err := fe.PredictBudgetExhaustion("p1364", 25, 0)
			if !tc.forecasts {
				assert.ErrorContains(t, err, "insufficient historical data")
				return
			}
			require.NoError(t, err)
			_, err = json.Marshal(x)
			require.NoError(t, err, "the exhaustion forecast must encode as JSON: %+v", x)
		})
	}
}

// TestAnalyzeBurnRate_OneDayHasNoTrend: with one day of history there is no
// trend to fit (#1364). The acceleration is 0, the direction says so, and the
// predictions are the one day's rate.
func TestAnalyzeBurnRate_OneDayHasNoTrend(t *testing.T) {
	burn, err := engineWithDays(t, []float64{12}, false).AnalyzeBurnRate("p1364", 30)
	require.NoError(t, err)
	assert.Equal(t, "insufficient_data", burn.TrendDirection)
	assert.Zero(t, burn.AccelerationRate)
	assert.Zero(t, burn.TrendStrength)
	assert.Equal(t, 12.0, burn.PredictedDailyRate30Days)
}

// TestLinearForecast_TwoDaysHaveNoConfidenceInterval: two points fit a line
// exactly, leaving no residual degrees of freedom, so the forecast has no
// confidence interval: null in JSON, not NaN (#1364).
func TestLinearForecast_TwoDaysHaveNoConfidenceInterval(t *testing.T) {
	f, err := engineWithDays(t, []float64{10, 20}, false).GenerateForecast("p1364", ForecastModelLinear, 90)
	require.NoError(t, err)
	assert.Equal(t, 2, f.HistoricalDays)
	assert.Nil(t, f.Confidence7Days)
	assert.Nil(t, f.Confidence30Days)
	assert.Nil(t, f.Confidence90Days)
}
