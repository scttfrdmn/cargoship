package cmd

import (
	"strings"
	"testing"
	"time"
)

// TestCycleInterval pins how ghostship run picks its interval (#1612 and its
// review): the config's scan_interval unless --interval is given, which wins
// with a warning; a negative scan_interval is ignored, and one below the
// minimum is raised to it, each with a warning, as an agent can already run
// such a config (validate-config and sign-config refuse both).
func TestCycleInterval(t *testing.T) {
	const minimum = time.Minute
	for _, tc := range []struct {
		flag    time.Duration
		flagSet bool
		scan    time.Duration
		every   time.Duration
		warning string
	}{
		{time.Hour, false, 0, time.Hour, ""},
		{time.Hour, false, 15 * time.Minute, 15 * time.Minute, ""},
		{time.Hour, true, 15 * time.Minute, time.Hour, "--interval 1h0m0s overrides the config's scan_interval 15m0s"},
		{time.Hour, true, time.Hour, time.Hour, ""},
		{time.Hour, false, -5 * time.Minute, time.Hour, "scan_interval -5m0s is negative, so it is ignored"},
		{time.Hour, true, -5 * time.Minute, time.Hour, "scan_interval -5m0s is negative, so it is ignored"},
		{time.Hour, false, 30 * time.Second, time.Minute, "scan_interval 30s is below the minimum, 1m0s"},
		{time.Hour, false, time.Millisecond, time.Minute, "scan_interval 1ms is below the minimum, 1m0s"},
		{time.Hour, true, 30 * time.Second, time.Hour, "--interval 1h0m0s overrides the config's scan_interval 30s"},
		// Round E: a --interval below the floor, such as a v0.51 compose
		// file's --interval 30s, is raised to it, as a scan_interval is.
		{30 * time.Second, true, 0, time.Minute, "--interval 30s is below the minimum, 1m0s, so a cycle runs every 1m0s"},
		{30 * time.Second, true, 15 * time.Minute, time.Minute, "--interval 30s is below the minimum, 1m0s"},
		{30 * time.Second, true, -5 * time.Minute, time.Minute, "--interval 30s is below the minimum, 1m0s"},
	} {
		every, warning := cycleInterval(tc.flag, tc.flagSet, tc.scan, minimum)
		if every != tc.every {
			t.Errorf("cycleInterval(%s, %v, %s) every = %s, want %s", tc.flag, tc.flagSet, tc.scan, every, tc.every)
		}
		if tc.warning == "" && warning != "" || !strings.Contains(warning, tc.warning) {
			t.Errorf("cycleInterval(%s, %v, %s) warning = %q, want %q", tc.flag, tc.flagSet, tc.scan, warning, tc.warning)
		}
	}
}
