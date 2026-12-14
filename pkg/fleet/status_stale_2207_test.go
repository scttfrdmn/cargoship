package fleet

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestWriterStatus_StaleAndHealthyAt pins #2207: Healthy reads only what the
// heartbeat says, so a writer that last checked in 30 days ago, with every
// source OK then, was healthy to fleet status and the dashboard while fleet
// monitor alerted on it as stale. Stale judges it as fleet monitor does,
// against the threshold or twice the cycle the heartbeat reports, and
// HealthyAt is Healthy and not stale.
func TestWriterStatus_StaleAndHealthyAt(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	ok := []SourceStatus{{Path: "/data", OK: true}}
	for _, tc := range []struct {
		name           string
		st             WriterStatus
		stale, healthy bool
	}{
		{"fresh", WriterStatus{UpdatedAt: now.Add(-time.Minute), Sources: ok}, false, true},
		{"30 days old", WriterStatus{UpdatedAt: now.Add(-30 * 24 * time.Hour), Sources: ok}, true, false},
		{"stored 30 days ago, by a clock that ran behind", WriterStatus{UpdatedAt: now, StoredAt: now.Add(-30 * 24 * time.Hour),
			Sources: ok}, true, false},
		{"just over the threshold", WriterStatus{UpdatedAt: now.Add(-DefaultStaleThreshold - time.Second), Sources: ok}, true, false},
		{"at the threshold", WriterStatus{UpdatedAt: now.Add(-DefaultStaleThreshold), Sources: ok}, false, true},
		{"10h old, signed for a 6h cycle", WriterStatus{UpdatedAt: now.Add(-10 * time.Hour), ScanIntervalSeconds: 6 * 3600,
			Sources: ok}, false, true},
		{"fresh, a source failed", WriterStatus{UpdatedAt: now, Sources: []SourceStatus{{Path: "/d", LastError: "boom"}}}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.stale, tc.st.Stale(now, DefaultStaleThreshold), "Stale")
			assert.Equal(t, tc.healthy, tc.st.HealthyAt(now, DefaultStaleThreshold), "HealthyAt")
		})
	}
	old := WriterStatus{UpdatedAt: now.Add(-30 * 24 * time.Hour), Sources: ok}
	assert.True(t, old.Healthy(), "Healthy still reads only the heartbeat")
}
