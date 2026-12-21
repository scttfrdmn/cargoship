package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// signalledAfterRead2646 swaps the commands' signal handler for one whose
// signal, sig, is caught and has cancelled the run's context, as a signal
// that lands just as the run's read of its files returns.
func signalledAfterRead2646(t *testing.T, sig os.Signal) {
	t.Helper()
	prev := signalHandler
	t.Cleanup(func() { signalHandler = prev })
	signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
		ctx, cancel := context.WithCancel(parent)
		cancel()
		return ctx, func() os.Signal { return sig }, func() {}
	}
}

// readers2646 are the two commands that read files out of an upload, with
// the signal each is sent and the exit code a run it stops gets.
var readers2646 = []struct {
	verb, done string
	sig        os.Signal
	code       int
}{
	{"restore", "restored", syscall.SIGINT, ExitInterrupted},
	{"download", "downloaded", syscall.SIGTERM, ExitTerminated},
}

// TestReadSignals_AFailureOfItsOwnKeepsItsExitCode pins #2646's review, item
// 2. A restore or download was taken for stopped by a signal when the
// signal had cancelled its context by the time its read of its files
// returned. So a read that failed on its own, as a checksum mismatch, with a
// signal just after, exited 130 or 143, and its error read as an
// interruption, to finish by running the command again with
// --skip-existing: a corrupt file looked like one a Ctrl-C stopped. It keeps
// its own exit code now, 1, and the signal is said in a warning.
func TestReadSignals_AFailureOfItsOwnKeepsItsExitCode(t *testing.T) {
	for _, rd := range readers2646 {
		t.Run(rd.verb, func(t *testing.T) {
			signalledAfterRead2646(t, rd.sig)
			_, signals := catchReadSignals(rd.verb, rd.done)
			signals.at("/dest", &existingFileFlags{})
			stats := &manifest.RestoreStats{Restored: 1, Failed: 1,
				Errors: []string{"b.txt: checksum mismatch (cargoship-test 2646)"}}
			signals.read(stats)

			var w bytes.Buffer
			err := signals.outcome(&w, readOutcomeError(stats, rd.verb, rd.done))
			require.Error(t, err)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.NotContains(t, err.Error(), "interrupted")
			assert.ErrorContains(t, err, "checksum mismatch (cargoship-test 2646)")
			assert.Contains(t, w.String(), signalName(rd.sig)+" arrived as the "+rd.verb+" failed on its own")
		})
	}
}

// TestReadSignals_StoppedOnlyWhenTheSignalFailedEveryFile is the rest of
// #2646's review, item 2: a run is stopped by the signal when every file it
// failed failed with the cancellation, judged as it returns.
func TestReadSignals_StoppedOnlyWhenTheSignalFailedEveryFile(t *testing.T) {
	canceled := "b.txt: " + context.Canceled.Error()
	tests := []struct {
		name    string
		stats   manifest.RestoreStats
		missing []string // paths download counts as failed after its read (countMissing)
		stopped bool
		warned  []string
	}{
		{name: "every failure the signal's",
			stats:   manifest.RestoreStats{Restored: 1, Failed: 2, Canceled: 2, Errors: []string{canceled}},
			stopped: true},
		{name: "one of its own among them",
			stats: manifest.RestoreStats{Restored: 1, Failed: 3, Canceled: 2,
				Errors: []string{canceled, "c.txt: checksum mismatch (cargoship-test 2646)"}},
			warned: []string{"failed on its own", "2 of the 3 file(s) it failed were stopped by ",
				"the 1 file(s) it ", " to /dest are kept. Once the other failures are dealt with, run the same command again " +
					"with --skip-existing"}},
		{name: "one counted after the read",
			stats:   manifest.RestoreStats{Failed: 1, Canceled: 1, Errors: []string{canceled}},
			missing: []string{"gone.txt"},
			warned:  []string{"failed on its own", "1 of the 2 file(s) it failed were stopped by "}},
	}
	for _, rd := range readers2646 {
		for _, tt := range tests {
			t.Run(rd.verb+"/"+tt.name, func(t *testing.T) {
				signalledAfterRead2646(t, rd.sig)
				_, signals := catchReadSignals(rd.verb, rd.done)
				signals.at("/dest", &existingFileFlags{})
				stats := tt.stats
				signals.read(&stats)
				countMissing(&stats, tt.missing)

				var w bytes.Buffer
				err := signals.outcome(&w, readOutcomeError(&stats, rd.verb, rd.done))
				require.Error(t, err)
				if tt.stopped {
					assert.Equal(t, rd.code, ExitCode(err), "%v", err)
					assert.ErrorContains(t, err, rd.verb+" interrupted by "+signalName(rd.sig))
					assert.ErrorContains(t, err, context.Canceled.Error(), "the run's own error is kept")
					assert.Empty(t, w.String())
					return
				}
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				assert.NotContains(t, err.Error(), "interrupted")
				for _, s := range tt.warned {
					assert.Contains(t, w.String(), s)
				}
			})
		}
	}
}

// TestReadSignals_ACancelledCallKeepsAFailureOfItsOwn pins the #2646
// review's third round, item 4. An error that wraps context.Canceled was
// taken for the signal's whatever the run's read showed, so a restore with a
// checksum failure before the signal, whose later call took the cancelled
// context (storage.Err(), download's readRefusal), exited 130. With the
// read's stats, the error decides only when the read failed nothing of its
// own; without them, it still does.
func TestReadSignals_ACancelledCallKeepsAFailureOfItsOwn(t *testing.T) {
	cancelled := fmt.Errorf("refused: couldn't check its storage: %w", context.Canceled)
	for _, rd := range readers2646 {
		t.Run(rd.verb+"/a failure of its own", func(t *testing.T) {
			signalledAfterRead2646(t, rd.sig)
			_, signals := catchReadSignals(rd.verb, rd.done)
			signals.at("/dest", &existingFileFlags{})
			signals.read(&manifest.RestoreStats{Restored: 1, Failed: 1,
				Errors: []string{"b.txt: checksum mismatch (cargoship-test 2646)"}})

			var w bytes.Buffer
			err := signals.outcome(&w, cancelled)
			require.Error(t, err)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Same(t, cancelled, err, "the run's own error")
			assert.Contains(t, w.String(), signalName(rd.sig)+" arrived as the "+rd.verb+" failed on its own")
		})
		for name, stats := range map[string]*manifest.RestoreStats{
			"no failure":            {Restored: 2},
			"every failure its":     {Restored: 1, Failed: 1, Canceled: 1},
			"before the read's end": nil,
		} {
			t.Run(rd.verb+"/"+name, func(t *testing.T) {
				signalledAfterRead2646(t, rd.sig)
				_, signals := catchReadSignals(rd.verb, rd.done)
				signals.at("/dest", &existingFileFlags{})
				if stats != nil {
					signals.read(stats)
				}
				var w bytes.Buffer
				err := signals.outcome(&w, cancelled)
				assert.Equal(t, rd.code, ExitCode(err), "the cancelled call is the signal's: %v", err)
			})
		}
	}
}
