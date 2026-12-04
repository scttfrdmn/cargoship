package cost

import (
	"context"
	"testing"
	"time"
	_ "time/tzdata" // America/Los_Angeles on a runner without a zoneinfo database

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1528: a report's window is whole calendar days on the reporter's clock.
// In America/Los_Angeles DST ends at 02:00 on Sunday 1 November 2026 (a
// 25-hour day) and starts at 02:00 on Sunday 14 March 2027 (a 23-hour day).
// "today" and "yesterday" ended 24 hours after midnight, so the last hour of
// the long day fell out of the window and the first hour of the day after the
// short one fell in; a custom range was parsed as UTC dates whatever the
// clock's zone.
func losAngeles(t *testing.T) *time.Location {
	t.Helper()
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	return la
}

func TestParsePeriod_CalendarDaysAcrossDST(t *testing.T) {
	la := losAngeles(t)
	at := func(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, la) }
	midnight := func(y int, m time.Month, d int) time.Time { return at(y, m, d, 0) }

	tests := []struct {
		name       string
		period     string
		now        time.Time
		start, end time.Time
	}{
		{"today, the 25-hour day DST ends", "today", at(2026, 11, 1, 12),
			midnight(2026, 11, 1), midnight(2026, 11, 2)},
		{"yesterday, the 25-hour day", "yesterday", at(2026, 11, 2, 9),
			midnight(2026, 11, 1), midnight(2026, 11, 2)},
		{"today, the 23-hour day DST starts", "today", at(2027, 3, 14, 12),
			midnight(2027, 3, 14), midnight(2027, 3, 15)},
		{"yesterday, the 23-hour day", "yesterday", at(2027, 3, 15, 9),
			midnight(2027, 3, 14), midnight(2027, 3, 15)},
		{"a custom day is the clock's date, not UTC's", "2026-11-01_to_2026-11-01", at(2026, 11, 20, 12),
			midnight(2026, 11, 1), midnight(2026, 11, 2)},
		{"a custom range across the change", "2026-10-31_to_2026-11-02", at(2026, 11, 20, 12),
			midnight(2026, 10, 31), midnight(2026, 11, 3)},
		{"a week across the change", "week", at(2026, 11, 4, 12),
			midnight(2026, 11, 1), midnight(2026, 11, 8)},
		{"UTC is unchanged", "today", time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC),
			time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := &CostReporter{clock: func() time.Time { return tt.now }}
			start, end, err := cr.parsePeriod(tt.period)
			require.NoError(t, err)
			assert.True(t, tt.start.Equal(start), "start = %v, want %v", start, tt.start)
			assert.True(t, tt.end.Equal(end), "end = %v, want %v", end, tt.end)
		})
	}
}

// reporterAt is a reporter on a clock stopped at now, holding records.
func reporterAt(now time.Time, records ...CostRecord) *CostReporter {
	cr := NewCostReporter(&config.CostReportingConfig{}, nil, nil, nil)
	cr.clock = func() time.Time { return now }
	cr.costs = records
	return cr
}

func spend(at time.Time, cost float64) CostRecord {
	return CostRecord{Timestamp: at, Operation: "upload", Service: "s3", Region: "us-east-1",
		StorageClass: "STANDARD", Cost: cost, SizeGB: 1, Currency: "USD", ProjectID: "p"}
}

// TestGenerateReport_TheLongDaysLastHour: spend at 23:30 on the day DST ends
// is that day's, in its report and its daily breakdown, and so is a record a
// fleet agent wrote in UTC (07:30Z on the 2nd is 23:30 PST on the 1st).
func TestGenerateReport_TheLongDaysLastHour(t *testing.T) {
	la := losAngeles(t)
	now := time.Date(2026, 11, 1, 23, 45, 0, 0, la)
	cr := reporterAt(now,
		spend(time.Date(2026, 11, 1, 8, 0, 0, 0, la), 1),
		spend(time.Date(2026, 11, 1, 23, 30, 0, 0, la), 2),
		spend(time.Date(2026, 11, 2, 7, 30, 0, 0, time.UTC), 4),
	)

	for _, report := range []func() (*CostSummary, error){
		func() (*CostSummary, error) { return cr.GenerateReport(context.Background(), "today") },
		func() (*CostSummary, error) { return cr.GenerateProjectReport(context.Background(), "p", "today") },
	} {
		s, err := report()
		require.NoError(t, err)
		assert.InDelta(t, 7.0, s.TotalCost, 1e-9, "the whole 25-hour day")
		assert.Equal(t, map[string]float64{"2026-11-01": 7}, s.DailyCosts, "by the clock's date")
		assert.InDelta(t, 7.0, s.Trends.DailyAverage, 1e-9, "one day, of 25 hours")
	}

	total, err := cr.GetProjectCostsByPeriod("p", "today")
	require.NoError(t, err)
	assert.InDelta(t, 7.0, total, 1e-9)
}

// TestGenerateReport_CustomRangeInCalendarDays: a two-day range across the
// change is the clock's two dates, 49 hours, and its daily average is over
// two days.
func TestGenerateReport_CustomRangeInCalendarDays(t *testing.T) {
	la := losAngeles(t)
	cr := reporterAt(time.Date(2026, 11, 20, 12, 0, 0, 0, la),
		spend(time.Date(2026, 10, 30, 23, 0, 0, 0, la), 100), // the day before
		spend(time.Date(2026, 10, 31, 1, 0, 0, 0, la), 3),
		spend(time.Date(2026, 11, 1, 20, 0, 0, 0, la), 5),
		spend(time.Date(2026, 11, 2, 0, 30, 0, 0, la), 100), // the day after
	)
	s, err := cr.GenerateReport(context.Background(), "2026-10-31_to_2026-11-01")
	require.NoError(t, err)
	assert.InDelta(t, 8.0, s.TotalCost, 1e-9)
	assert.Equal(t, map[string]float64{"2026-10-31": 3, "2026-11-01": 5}, s.DailyCosts)
	assert.InDelta(t, 4.0, s.Trends.DailyAverage, 1e-9, "$8 over two days")
	assert.InDelta(t, 28.0, s.Trends.WeeklyAverage, 1e-9)
}
