package fleet

import (
	"math"
	"testing"
	"time"
)

// TestWriterStatus_StaleThreshold: a writer is given twice the cycle its
// heartbeat reports when that is longer than the threshold (#1612). The
// #1663 review: the allowance, not the cycle, is capped at
// MaxReportedCycleInterval, so a dead writer whose last heartbeat claimed a
// week's cycle hid for two; and a signed config's scan_interval, the
// operator's, is used over the cycle a writer reports.
func TestWriterStatus_StaleThreshold(t *testing.T) {
	const threshold = 2 * time.Hour
	for _, tc := range []struct {
		scan, cycle int64
		want        time.Duration
	}{
		{0, 0, threshold},                            // --once, or an agent before v0.52.0
		{0, 3600, threshold},                         // hourly: 2h is enough
		{0, 6 * 3600, 12 * time.Hour},                // flag mode, --interval 6h
		{0, -1, threshold},                           // nonsense
		{0, math.MaxInt64, MaxReportedCycleInterval}, // would overflow a Duration
		{0, 30 * 24 * 3600, MaxReportedCycleInterval},
		{0, 7 * 24 * 3600, MaxReportedCycleInterval}, // twice a week is two weeks
		{0, 4 * 24 * 3600, MaxReportedCycleInterval},
		{6 * 3600, 0, 12 * time.Hour},             // signed scan_interval: 6h
		{6 * 3600, 7 * 24 * 3600, 12 * time.Hour}, // the signed value wins over a cycle
		{3600, 7 * 24 * 3600, threshold},
		{math.MaxInt64, 0, MaxReportedCycleInterval},
		{-1, 6 * 3600, 12 * time.Hour}, // a nonsense signed value isn't one
	} {
		st := WriterStatus{ScanIntervalSeconds: tc.scan, CycleIntervalSeconds: tc.cycle}
		if got := st.StaleThreshold(threshold); got != tc.want {
			t.Errorf("StaleThreshold with scan_interval_seconds %d, cycle_interval_seconds %d = %s, want %s",
				tc.scan, tc.cycle, got, tc.want)
		}
	}
	// A threshold above the cap is the operator's, and stands.
	if got := (WriterStatus{CycleIntervalSeconds: 30 * 24 * 3600}).StaleThreshold(10 * 24 * time.Hour); got != 10*24*time.Hour {
		t.Errorf("StaleThreshold(10d) = %s, want 10d", got)
	}
}
