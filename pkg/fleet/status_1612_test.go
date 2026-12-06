package fleet

import (
	"math"
	"testing"
	"time"
)

// TestWriterStatus_StaleThreshold: a writer is given twice the cycle its
// heartbeat reports when that is longer than the threshold (#1612), and the
// writer-set value is capped, so a huge or overflowing one can't hide it.
func TestWriterStatus_StaleThreshold(t *testing.T) {
	const threshold = 2 * time.Hour
	for _, tc := range []struct {
		seconds int64
		want    time.Duration
	}{
		{0, threshold},             // --once, or an agent before v0.52.0
		{3600, threshold},          // hourly: 2h is enough
		{6 * 3600, 12 * time.Hour}, // scan_interval: 6h
		{-1, threshold},            // nonsense
		{math.MaxInt64, 2 * MaxReportedCycleInterval}, // would overflow a Duration
		{30 * 24 * 3600, 2 * MaxReportedCycleInterval},
	} {
		if got := (WriterStatus{CycleIntervalSeconds: tc.seconds}).StaleThreshold(threshold); got != tc.want {
			t.Errorf("StaleThreshold with cycle_interval_seconds %d = %s, want %s", tc.seconds, got, tc.want)
		}
	}
}
