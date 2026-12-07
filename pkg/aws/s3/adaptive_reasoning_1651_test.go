package s3

import (
	"strings"
	"testing"
	"time"
)

// TestGetRecommendations_ReasoningCitesOnlyAMeasurement pins #1651 item 5 (a
// #1449 residue): with no network sample the reasoning read "Based on poor
// network conditions (0.0 MB/s avg)", a condition and a bandwidth nothing
// measured. It now says none was measured, and cites a measurement when there
// is one.
func TestGetRecommendations_ReasoningCitesOnlyAMeasurement(t *testing.T) {
	cfg := AdaptiveConfig{MinChunkSize: 5 << 20, MaxChunkSize: 100 << 20, MaxConcurrency: 10}

	unmeasured := NewAdaptiveUploader(nil, cfg).GetRecommendations(50<<20, "application/octet-stream").Reasoning
	for _, bad := range []string{"MB/s avg", "poor", "network conditions ("} {
		if strings.Contains(unmeasured, bad) {
			t.Errorf("with no network sample the reasoning cites %q: %s", bad, unmeasured)
		}
	}
	if !strings.Contains(unmeasured, "no network measurement") {
		t.Errorf("the reasoning should say nothing was measured: %s", unmeasured)
	}

	failed := NewAdaptiveUploader(nil, cfg)
	failed.RecordNetworkSample(NetworkSample{Timestamp: time.Now(), Bandwidth: 50, Success: false})
	if r := failed.GetRecommendations(50<<20, "application/octet-stream").Reasoning; strings.Contains(r, "MB/s avg") {
		t.Errorf("a failed sample measures no bandwidth, but the reasoning cites one: %s", r)
	}

	measured := NewAdaptiveUploader(nil, cfg)
	measured.RecordNetworkSample(NetworkSample{Timestamp: time.Now(), Bandwidth: 10, Latency: 100 * time.Millisecond, Success: true})
	if r := measured.GetRecommendations(50<<20, "application/octet-stream").Reasoning; !strings.Contains(r, "good network conditions (10.0 MB/s avg)") {
		t.Errorf("a measured bandwidth should be cited: %s", r)
	}
}
