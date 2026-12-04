package cost

import (
	"log/slog"
	"testing"
	"time"
	_ "time/tzdata" // America/Los_Angeles on a runner without a zoneinfo database

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// windowCase is a clock, and a record half an hour inside or outside the
// window of the days calendar days before it, across a DST change in
// America/Los_Angeles, whatever TZ the test runs under (2027: spring forward
// on Sunday 14 March, fall back on Sunday 7 November). A window of days×24
// hours starts an hour off the calendar one.
type windowCase struct {
	name   string
	now    time.Time
	offset time.Duration // the edge record's time from now.AddDate(0, 0, -days)
	inside bool
}

func windowCases(t *testing.T, days int) []windowCase {
	t.Helper()
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	cases := []windowCase{
		// Fall back: the 24-hour window starts an hour after the calendar
		// one, so it dropped a record from the window's first half hour.
		{"fall back, a record inside", time.Date(2027, time.November, 10, 12, 0, 0, 0, la), 30 * time.Minute, true},
		// Spring forward: it starts an hour before, so it took in a record
		// from before the window.
		{"spring forward, a record outside", time.Date(2027, time.March, 20, 12, 0, 0, 0, la), -30 * time.Minute, false},
	}
	for _, c := range cases {
		calendar := c.now.AddDate(0, 0, -days)
		hours := c.now.Add(-time.Duration(days) * 24 * time.Hour)
		edge := calendar.Add(c.offset)
		// The premise: days×24 hours puts the edge record on the other side.
		require.NotEqual(t, edge.After(calendar), edge.After(hours), "%s: the 24-hour window must disagree", c.name)
	}
	return cases
}

// edgeReporter records $10 at c's edge record, days calendar days back, and
// $10 now.
func edgeReporter(c windowCase, days int) *CostReporter {
	r := NewCostReporter(&config.CostReportingConfig{Enabled: true}, nil, nil, slog.Default())
	for _, at := range []time.Time{c.now.AddDate(0, 0, -days).Add(c.offset), c.now} {
		r.RecordCost(CostRecord{Timestamp: at, Operation: "upload", Service: "s3", Region: "us-east-1",
			SizeGB: 0.1, Cost: 10, Currency: "USD", ProjectID: "p1565"})
	}
	return r
}

// TestAnalyzeBurnRate_CalendarDayWindow pins #1565: the burn rate's window of
// days was now − days×24h, which across a DST change starts an hour off the
// calendar day, so a record days calendar days old fell out (fall back), or
// one older came in (spring forward). It is now days calendar days (AddDate),
// like the calendar days of its series (#843, #1528). With $10 at the edge and
// $10 now, the series runs from the edge's day, idle days at $0, only when the
// edge record is in the window.
func TestAnalyzeBurnRate_CalendarDayWindow(t *testing.T) {
	const days = 30
	for _, c := range windowCases(t, days) {
		t.Run(c.name, func(t *testing.T) {
			fe := NewForecastEngine(edgeReporter(c, days))
			fe.now = func() time.Time { return c.now }
			a, err := fe.AnalyzeBurnRate("p1565", days)
			require.NoError(t, err)
			if c.inside {
				assert.Zero(t, a.MinDailyRate, "the edge record is in the window: the series starts on its day")
			} else {
				assert.Equal(t, 10.0, a.MinDailyRate, "the edge record is outside the window: only today's $10")
			}
		})
	}
}

// TestBuildDailySeries_CalendarDayWindow pins #1565 for the forecasts'
// history, the forecastHistoricalDays they train on: it was now − 90×24h.
func TestBuildDailySeries_CalendarDayWindow(t *testing.T) {
	for _, c := range windowCases(t, forecastHistoricalDays) {
		t.Run(c.name, func(t *testing.T) {
			fe := NewForecastEngine(edgeReporter(c, forecastHistoricalDays))
			fe.now = func() time.Time { return c.now }
			series, err := fe.buildDailySeries("p1565")
			require.NoError(t, err)
			want := 10.0
			if c.inside {
				want = 20
			}
			assert.Equal(t, want, series[len(series)-1].cumulative, "the history's total")
		})
	}
}

// TestGenerateForecast_PartialHistoryWindow pins #1565 for a forecast's
// PartialHistory, which says carried-forward totals overlap its history: that
// history starts forecastHistoricalDays calendar days back too, as the series
// the forecast is trained on does.
func TestGenerateForecast_PartialHistoryWindow(t *testing.T) {
	daily := make([]float64, 30)
	for i := range daily {
		daily[i] = 10
	}
	for _, c := range windowCases(t, forecastHistoricalDays) {
		t.Run(c.name, func(t *testing.T) {
			r := reporterWithDaysAt(t, c.now, daily)
			last := c.now.AddDate(0, 0, -forecastHistoricalDays).Add(c.offset)
			r.carried = map[string]CarriedTotals{"p1364": {Records: 1, Cost: 1, SizeGB: 0.1, First: last.Add(-time.Hour), Last: last}}
			fe := NewForecastEngine(r)
			fe.now = func() time.Time { return c.now }
			f, err := fe.GenerateForecast("p1364", ForecastModelLinear, 30)
			require.NoError(t, err)
			assert.Equal(t, c.inside, f.PartialHistory, "carried totals that end at the edge overlap the history only inside it")
		})
	}
}
