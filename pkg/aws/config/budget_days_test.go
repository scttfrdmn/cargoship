package config

import (
	"testing"
	"time"
	_ "time/tzdata" // America/Los_Angeles on any runner
)

// TestBudgetPeriod_DayCountsAcrossDST is #1247's aside: the day counts took
// 24-hour steps through a duration, so a month with a DST change, or a count
// taken just after one, came out a day off. November 2026 (DST ends on the
// 1st) reported 31 total days. The counts are calendar days.
func TestBudgetPeriod_DayCountsAcrossDST(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	monthly := BudgetPeriod{Type: BudgetPeriodMonthly}

	cases := []struct {
		name                      string
		ref                       time.Time
		elapsed, remaining, total int
	}{
		// DST ends 2026-11-01: the month is 30 days and one hour long.
		{"November, DST ends", time.Date(2026, 11, 15, 12, 0, 0, 0, la), 14, 15, 30},
		// DST starts 2026-03-08: just after midnight on the 9th, 8 calendar
		// days have passed but only 7 days and 23 hours.
		{"March, just after DST starts", time.Date(2026, 3, 9, 0, 30, 0, 0, la), 8, 22, 31},
		{"March, last day", time.Date(2026, 3, 31, 23, 30, 0, 0, la), 30, 0, 31},
		{"July, no DST change", time.Date(2026, 7, 10, 9, 0, 0, 0, la), 9, 21, 31},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, _ := monthly.GetDaysElapsed(c.ref); got != c.elapsed {
				t.Errorf("GetDaysElapsed = %d, want %d", got, c.elapsed)
			}
			if got, _ := monthly.GetDaysRemaining(c.ref); got != c.remaining {
				t.Errorf("GetDaysRemaining = %d, want %d", got, c.remaining)
			}
			if got, _ := monthly.GetTotalDays(c.ref); got != c.total {
				t.Errorf("GetTotalDays = %d, want %d", got, c.total)
			}
		})
	}
}

// TestCalendarDaysBetween counts dates, not 24-hour steps.
func TestCalendarDaysBetween(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	start := time.Date(2026, 10, 25, 23, 0, 0, 0, la)
	for i := 0; i <= 40; i++ {
		day := start.AddDate(0, 0, i)
		if got := CalendarDaysBetween(start, day); got != i {
			t.Errorf("CalendarDaysBetween(%s, %s) = %d, want %d", start, day, got, i)
		}
		if got := CalendarDaysBetween(day, start); got != -i {
			t.Errorf("CalendarDaysBetween(%s, %s) = %d, want %d", day, start, got, -i)
		}
	}
	// The same date is 0 days whatever the hour; the next date is 1.
	if got := CalendarDaysBetween(time.Date(2026, 11, 1, 0, 0, 0, 0, la), time.Date(2026, 11, 1, 23, 59, 0, 0, la)); got != 0 {
		t.Errorf("same day = %d, want 0", got)
	}
	if got := CalendarDaysBetween(time.Date(2026, 11, 1, 23, 59, 0, 0, la), time.Date(2026, 11, 2, 0, 1, 0, 0, la)); got != 1 {
		t.Errorf("next day = %d, want 1", got)
	}
	// The second time is read in the first's location.
	if got := CalendarDaysBetween(time.Date(2026, 11, 1, 20, 0, 0, 0, la), time.Date(2026, 11, 2, 3, 0, 0, 0, time.UTC)); got != 0 {
		t.Errorf("03:00 UTC on the 2nd is the 1st in Los Angeles: got %d, want 0", got)
	}
}
