//go:build integration

package cmd

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// cutShort2641 answers a GET with the start of a body it says is longer,
// then closes the connection: a response cut short, which the client reads
// to an unexpected EOF (the #2641 review, round 11).
func cutShort2641(w http.ResponseWriter) {
	w.Header().Set("Content-Length", "4096")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("cargoship-test 2641"))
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
		// The #2641 review, round 11: bytes that don't decode are the
		// manifest's fault only once read in full.
		{name: "S3's response is cut short", fail: cutShort2641, says: "unexpected EOF"},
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

// TestBalanceDryRun_ACheckItCantMakeIsUnknown pins the #2641 review, round
// 8, 3: a dry run whose check of how --execute would store its new chunks
// failed, as when the role may not read the bucket's default encryption
// (s3:GetEncryptionConfiguration, which v0.54.0's dry run never read),
// failed with that error, exit 1, and returned before it said the refusals
// it had found: a chain a read refuses went unsaid. A check it can't make is
// an unknown storage class now, as a HEAD that fails is, and the dry run
// says each refusal it found.
func TestBalanceDryRun_ACheckItCantMakeIsUnknown(t *testing.T) {
	for i, tc := range []struct {
		name string
		// planted stores the manifest again outside its data's key, which a
		// read refuses.
		planted bool
	}{
		{name: "with nothing else to say"},
		{name: "with a chain a read refuses", planted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			key := e.newKey(t)
			prefix := fmt.Sprintf("balance2641unknown%d", i)
			var m *manifest.Manifest
			if tc.planted {
				m = e.keyedChunked2614(t, prefix, key, 12, 2048)
				planted := *m
				planted.Encryption = nil
				e.storeOutsideKMS2614(t, &planted)
			} else {
				e.defaultKMS2641(t, key)
				m = e.chunked2641(t, prefix, 12, 2048)
			}
			before := e.keys(t, prefix)
			var fired atomic.Bool
			raceProxy(t, &raceStep{every: true,
				match: func(r *http.Request) bool {
					return r.Method == http.MethodGet && r.URL.Query().Has("encryption")
				},
				serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
					fired.Store(true)
					refused(w)
				}})

			out, err := e.balance(t, prefix, m.UploadID, nil, "--dry-run", "--threshold", "1.01")
			t.Logf("%s\nerr: %v", out, err)
			require.True(t, fired.Load(), "the dry run read the bucket's default:\n%s", out)
			assert.Contains(t, out, "Storage class:     unknown", "it couldn't tell how the new chunks would be stored")
			assert.Contains(t, out, "s3:GetEncryptionConfiguration", "it names what it couldn't read")
			assert.Contains(t, out, "AccessDenied")
			assert.NotContains(t, out, "--execute would refuse", "a check it couldn't make found no refusal")
			assert.Equal(t, before, e.keys(t, prefix), "nothing written")
			if !tc.planted {
				require.NoError(t, err, "a check a dry run couldn't make doesn't fail it:\n%s", out)
				assert.NotContains(t, out, "would be REFUSED")
				return
			}
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, out, "⛔ This balance --execute would be REFUSED: refusing to balance "+m.UploadID,
				"the chain a read refuses is said")
			assert.Contains(t, out, "isn't one a read trusts")
		})
	}
}

// TestBalanceDryRun_AVersionWithNothingToBalanceSaysItsRefusals pins the
// merge of #2698 into #2641: a version with nothing to balance (#2630), a
// deletion-only one, said so and exited 0 in a dry run, saying only a
// relocated copy's refusal. --execute refuses it before that when a read
// refuses its chain, so the dry run, which says what --execute would
// refuse, says that too now, exit 1.
func TestBalanceDryRun_AVersionWithNothingToBalanceSaysItsRefusals(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2641 a\n", "b.txt": "cargoship-test 2641 b\n"})
	const prefix = "balance2641nothing"
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	parent, head := vs[0], vs[1]
	if head.PreviousManifestID != parent.UploadID {
		parent, head = head, parent
	}
	require.Equal(t, parent.UploadID, head.PreviousManifestID)
	require.Empty(t, head.Files, "the head is deletion-only")
	e.putObject(t, manifest.UploadKey(prefix, parent.UploadID, manifest.ManifestFileNameGZ), "not a manifest")
	before := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run"}, {"--execute", "--yes"}} {
		out, err := e.balance(t, prefix, head.UploadID, nil, args...)
		t.Logf("%v:\n%s\nerr: %v", args, out, err)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.Contains(t, out+err.Error(), "No flag gets past this", "%v: the chain a read refuses is said", args)
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing written", args)
	}
}
