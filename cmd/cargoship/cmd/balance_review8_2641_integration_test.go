//go:build integration

package cmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBalanceDryRun_ASignalItTakesAsItPlansIsItsInterruption pins the #2641
// review, round 8, 1: a dry run installs the signal handler (round 7, 2),
// so the first SIGINT or SIGTERM only cancels its context. RebalanceShards
// plans without looking at it, and the dry run then prints, so one that
// arrived then ended a run that returned nil: the deferred handler says a
// signal only of a run that failed, and the dry run exited 0, its report
// presented as complete. Before the handler, v0.54.0's dry run died at once,
// exit 130. A signal the handler took is the run's interruption now, exit
// 130, whenever it arrived, and the plan isn't presented as a result.
func TestBalanceDryRun_ASignalItTakesAsItPlansIsItsInterruption(t *testing.T) {
	for _, tc := range []struct {
		name string
		// signal swaps in a handler that takes SIGINT where the row says.
		signal func(t *testing.T)
		// planned is whether the plan was printed before it arrived.
		planned bool
	}{
		// Taken as the run plans, which reads no context: nothing it asks
		// of S3 after fails for it.
		{name: "as it plans", signal: func(t *testing.T) { signalTaken(t, os.Interrupt)() }},
		// Taken as its handler is stopped, once it has printed (signalAtStop).
		{name: "as it prints", planned: true, signal: func(t *testing.T) { signalAtStop(t, os.Interrupt) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "balance2641drytaken"
			m := e.chunked2641(t, prefix, 12, 2048)
			before := e.keys(t, prefix)
			tc.signal(t)

			out, err := e.balance(t, prefix, m.UploadID, nil, "--dry-run", "--threshold", "1.01")
			t.Log(out)
			require.Error(t, err, "a dry run a signal interrupted exited 0:\n%s", out)
			assert.Equal(t, ExitInterrupted, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "balance of "+m.UploadID+" interrupted by SIGINT before it wrote anything, "+
				"so the upload is as it was")
			if !tc.planned {
				assert.NotContains(t, out, "Dry Run Results", "what it planned isn't presented as the dry run's result")
			}
			assert.Equal(t, before, e.keys(t, prefix), "nothing written")
		})
	}
}
