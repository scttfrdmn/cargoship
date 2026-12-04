package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOrphanState_Refusal pins #1563's guard: an upload with no manifest is
// deleted only once nothing under it has been written, and no multipart
// upload under it has received a part, for orphanQuietPeriod, by S3's clock.
func TestOrphanState_Refusal(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	quiet := now.Add(-2 * orphanQuietPeriod)
	tests := []struct {
		name string
		st   *orphanState
		want string
	}{
		{"no orphan", nil, ""},
		{"quiet", &orphanState{objects: 3, written: quiet, now: now}, ""},
		{"quiet, with stale multipart uploads", &orphanState{objects: 3, written: quiet, stale: 2, now: now}, ""},
		{"only stale multipart uploads", &orphanState{stale: 1, now: now}, ""},
		{"an object written recently", &orphanState{objects: 3, written: now.Add(-time.Minute), now: now}, "an object under it was written 1m0s ago"},
		{"a part received recently", &orphanState{objects: 3, written: quiet, active: now.Add(-30 * time.Second), now: now},
			"received a part 30s ago"},
		{"a manifest stored meanwhile", &orphanState{objects: 3, written: quiet, manifest: true, now: now}, "a manifest of it is stored now"},
		{"a clock ahead of S3's can't hide a write", &orphanState{objects: 1, written: now.Add(time.Minute), now: now}, "written 0s ago"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.st.refusal("20261204-orphan")
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}
