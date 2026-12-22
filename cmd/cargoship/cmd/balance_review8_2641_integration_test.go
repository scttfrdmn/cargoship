//go:build integration

package cmd

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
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

// slowDown2641 answers a request with 503 SlowDown, as S3 throttles one.
func slowDown2641(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>SlowDown</Code>` +
		`<Message>cargoship-test 2641: please reduce your request rate</Message></Error>`))
}

// TestBalance_AFailedReadOfTheChainIsNoRefusal pins the #2641 review, round
// 8, 2: every failure to resolve the version chain was a refusal with no
// way past it, "No flag gets past this: store that version's manifest
// again ... or write a full version (sync --force)", and a dry run, or
// --repair, said the run would be REFUSED, exit 1. That is the advice for a
// manifest that is gone or isn't one, which costs a full version: a read S3
// denied or throttled says nothing of the manifest. Such a failure is the
// run's error now, as it is: no refusal, no advice. A manifest that isn't one
// is refused as before.
func TestBalance_AFailedReadOfTheChainIsNoRefusal(t *testing.T) {
	for i, tc := range []struct {
		name string
		// fail answers the read of the version the chain builds on; nil
		// stores something there that isn't a manifest.
		fail func(w http.ResponseWriter)
		says string
	}{
		{name: "S3 denies the read", fail: refused, says: "AccessDenied"},
		{name: "S3 throttles the read", fail: slowDown2641, says: "SlowDown"},
		{name: "it isn't a manifest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("balance2641read%d", i)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2641 a\n"})
			require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
			touchFile(t, src, "b.txt", "cargoship-test 2641 b\n", time.Now().Add(time.Minute))
			require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			parent, child := vs[0], vs[1]
			if child.PreviousManifestID != parent.UploadID {
				parent, child = child, parent
			}
			require.Equal(t, parent.UploadID, child.PreviousManifestID)
			key := manifest.UploadKey(prefix, parent.UploadID, manifest.ManifestFileNameGZ)
			if tc.fail == nil {
				e.putObject(t, key, "not a manifest")
			} else {
				raceProxy(t, &raceStep{every: true,
					match: func(r *http.Request) bool {
						return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+key)
					},
					serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) { tc.fail(w) }})
			}

			for _, args := range [][]string{{"--dry-run"}, {"--repair"}} {
				out, err := e.balance(t, prefix, child.UploadID, nil, args...)
				t.Log(out)
				require.Error(t, err, "%v:\n%s", args, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				if tc.fail == nil {
					assert.Contains(t, out+err.Error(), "No flag gets past this", "%v", args)
					assert.Contains(t, out, "would be REFUSED", "%v", args)
					continue
				}
				assert.ErrorContains(t, err, tc.says, "%v", args)
				assert.ErrorContains(t, err, parent.UploadID, "%v: it names the version it couldn't read", args)
				assert.NotContains(t, out+err.Error(), "No flag gets past this", "%v: a failed read isn't the manifest's", args)
				assert.NotContains(t, out+err.Error(), "sync --force", "%v", args)
				assert.NotContains(t, out, "would be REFUSED", "%v: a failed read is no refusal", args)
			}
		})
	}
}
