//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// signalAtStop swaps the commands' signal handler for one that receives sig
// as it is stopped: delivered once the run's work has ended, before the
// handler took it, as a Ctrl-C can be (#2038).
func signalAtStop(t *testing.T, sig os.Signal) {
	t.Helper()
	prev := signalHandler
	t.Cleanup(func() { signalHandler = prev })
	signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
		ch := make(chan os.Signal, 1)
		var once sync.Once
		return cancelOnSignals(parent, ch, func() { once.Do(func() { ch <- sig }) })
	}
}

// signalTaken swaps the commands' signal handler for one that takes sig
// when take is called, without stopping the run: as the handler takes a
// signal just after the run's last look at its context, too late to stop it.
func signalTaken(t *testing.T, sig os.Signal) (take func()) {
	t.Helper()
	prev := signalHandler
	t.Cleanup(func() { signalHandler = prev })
	var got atomic.Bool
	signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
		ctx, cancel := context.WithCancel(parent)
		return ctx, func() os.Signal {
			if got.Load() {
				return sig
			}
			return nil
		}, cancel
	}
	return func() { got.Store(true) }
}

// refused answers a request with 403 AccessDenied.
func refused(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
		`<Message>cargoship-test 2038: the write is refused</Message></Error>`))
}

// refuseChunkWrite answers a chunk write with 403 AccessDenied, so the run
// fails on its own.
func refuseChunkWrite(w http.ResponseWriter, _ *http.Request) bool {
	refused(w)
	return true
}

// requireOwnFailure checks that err is the failure of a run that failed on
// its own, not an interruption, and that out says sig arrived as what failed.
func requireOwnFailure(t *testing.T, err error, out, sig, what string) {
	t.Helper()
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "the run's own failure, not an interruption: %v", err)
	var stopped *InterruptedError
	assert.False(t, errors.As(err, &stopped), "%v", err)
	assert.NotContains(t, err.Error(), "interrupted by", "%v", err)
	assert.Contains(t, out, "⚠️  "+sig+" arrived as "+what+" failed on its own; its error is reported, not an interruption")
	assert.Equal(t, 1, strings.Count(out, " arrived "), "said once: %s", out)
}

// TestUpload_ASignalAsItFailsReportsTheFailure pins the #2038 review's Low 1
// for upload. A signal that arrived as a run that failed on its own ended
// made the failure an interruption: exit 130, the run's own error unsaid,
// and "the resume state is kept; run the same command with --resume", though
// the failed run's cleanup had removed what it stored. The run's own failure
// is reported, exit 1, with a line that the signal arrived. A signal as a run
// completes is said to have come after it.
func TestUpload_ASignalAsItFailsReportsTheFailure(t *testing.T) {
	t.Run("a run that failed", func(t *testing.T) {
		e := newUploadEmulator(t)
		useEndpoint(t, chunkProxy(t, refuseChunkWrite))
		signalAtStop(t, syscall.SIGINT)
		const prefix = "signal-fails-upload-2038"
		out, err := e.upload(t, smallTree(t), prefix, "--direct-upload=false")
		require.Error(t, err, out)
		requireOwnFailure(t, err, out, "SIGINT", "upload "+failedUploadIDIn(out))
		assert.ErrorContains(t, err, "pipeline completed with")
		assert.NotContains(t, err.Error(), "--resume")
	})
	t.Run("a run that completed", func(t *testing.T) {
		e := newUploadEmulator(t)
		signalAtStop(t, syscall.SIGTERM)
		const prefix = "signal-completes-upload-2038"
		out, err := e.upload(t, smallTree(t), prefix)
		require.NoError(t, err, out)
		ms := e.manifestsUnder(t, prefix)
		require.Len(t, ms, 1)
		assert.Contains(t, out, "⚠️  SIGTERM arrived after upload "+ms[0].UploadID+" completed; the upload is complete")
	})
}

// failedUploadIDIn returns the upload ID out names in "arrived as upload <id> ", or "".
func failedUploadIDIn(out string) string {
	_, rest, ok := strings.Cut(out, "arrived as upload ")
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, " ")
	return id
}

// TestResumeCmd_ASignalAsItFailsReportsTheFailure pins the #2038 review's
// Low 1 for `cargoship resume`: a resume that fails on its own, as a signal
// arrives, reports its own failure, exit 1, with a line that the signal
// arrived, not "interrupted by SIGINT", exit 130.
func TestResumeCmd_ASignalAsItFailsReportsTheFailure(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "signal-fails-resume-2038"
	id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	e.interruptedPipelineUpload(t, src, prefix, id, "")
	useEndpoint(t, chunkProxy(t, refuseChunkWrite))
	signalAtStop(t, syscall.SIGINT)

	out, err := runResumeCmd(t, id)
	requireOwnFailure(t, err, out, "SIGINT", "upload "+id)
	assert.ErrorContains(t, err, "the write is refused", "the error that failed the upload")
	assert.Contains(t, out, "Resume failed")
	_, serr := resume.LoadState(id)
	assert.NoError(t, serr, "a failed resume keeps its state, as without the signal")
}

// TestCreateUpload_ASignalAsItFailsReportsTheFailure pins the #2038 review's
// Low 2 for create upload. A signal delivered as a directory's upload failed
// on its own, after the run's check, was caught by the deferred stop and
// never read, so the failure said nothing of it; one taken before the check
// made the failure an interruption, exit 130. Either way the failure is the
// run's own now, exit 1, with a line that the signal arrived, as upload says.
func TestCreateUpload_ASignalAsItFailsReportsTheFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signal func(t *testing.T) (take func())
	}{
		{"delivered as the handler stops", func(t *testing.T) func() { signalAtStop(t, syscall.SIGINT); return func() {} }},
		{"taken as the run fails", func(t *testing.T) func() { return signalTaken(t, syscall.SIGINT) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			take := tc.signal(t)
			useEndpoint(t, chunkProxy(t, func(w http.ResponseWriter, r *http.Request) bool {
				take()
				return refuseChunkWrite(w, r)
			}))
			prefix := "signal-fails-create-2038-" + strings.ReplaceAll(tc.name, " ", "-")
			// --shards packs the small tree into chunks, whose writes are refused.
			out, err := e.createUpload(t, smallTree(t), "--prefix", prefix, "--shards", "2")
			require.Error(t, err, out)
			requireOwnFailure(t, err, out, "SIGINT", "upload "+failedUploadIDIn(out))
			assert.ErrorContains(t, err, "pipeline completed with")
		})
	}
}

// TestCreateUpload_ASignalAsALaterDirectoryFailsNamesNoEarlierUpload pins
// the #2038 review round 2's nit 1. The line for a signal as the run failed
// on its own named the upload the run was last at, which a directory that
// completed left set: when the next directory's pipeline couldn't be set
// up, the line said the completed upload had failed. It names none now.
func TestCreateUpload_ASignalAsALaterDirectoryFailsNamesNoEarlierUpload(t *testing.T) {
	e := newUploadEmulator(t)
	signalAtStop(t, syscall.SIGINT)
	prev := newDirPipeline
	t.Cleanup(func() { newDirPipeline = prev })
	var setUp atomic.Int32
	newDirPipeline = func(cfg *pipeline.PipelineConfig) (*pipeline.Pipeline, error) {
		if setUp.Add(1) == 2 {
			return nil, errors.New("cargoship-test 2038: the second directory's pipeline is refused")
		}
		return prev(cfg)
	}
	const prefix = "signal-later-dir-create-2038"
	first, second := smallTree(t), smallTree(t)
	out, err := e.createUpload(t, first, second, "--prefix", prefix)
	require.Error(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1, "the first directory's upload completed")
	assert.ErrorContains(t, err, "failed to create pipeline for "+second)
	requireOwnFailure(t, err, out, "SIGINT", "create upload")
	assert.NotContains(t, out, ms[0].UploadID+" failed", "the completed upload didn't fail")
}

// TestCreateUpload_ASignalAsTheHandlerStopsIsWarnedOf pins the #2038
// review's nit 1: create upload stops its handler before the last check, so
// a signal delivered as the handler stops, after the last directory's upload
// completed, is said to have come after it. Without that stop, the check
// read nothing, and the deferred stop took the signal in silence, exit 0.
func TestCreateUpload_ASignalAsTheHandlerStopsIsWarnedOf(t *testing.T) {
	e := newUploadEmulator(t)
	signalAtStop(t, syscall.SIGINT)
	const prefix = "signal-at-stop-create-2038"
	out, err := e.createUpload(t, smallTree(t), "--prefix", prefix)
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	assert.Contains(t, out, "⚠️  SIGINT arrived after upload "+ms[0].UploadID+" completed; the upload is complete")
	assert.Equal(t, 1, strings.Count(out, " arrived "), "said once: %s", out)
}

// TestBalanceExecute_ASignalAsItFailsReportsTheFailure pins the #2038
// review's Low 2 for balance --execute, before its updated manifest is
// stored. A signal delivered as the run failed on its own was caught by the
// deferred stop and never read, so the failure said nothing of it; one taken
// before the run's check made the failure an interruption, exit 130, as the
// rebalance failed or its manifest's write was refused. Each is the run's own
// failure now, exit 1, with a line that the signal arrived, as upload says.
func TestBalanceExecute_ASignalAsItFailsReportsTheFailure(t *testing.T) {
	isManifestPut := func(id string) func(*http.Request) bool {
		return func(r *http.Request) bool {
			return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
		}
	}
	isNewChunk := func(string) func(*http.Request) bool {
		return func(r *http.Request) bool {
			return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/chunk-rebalance-") &&
				r.Header.Get("X-Amz-Copy-Source") == ""
		}
	}
	for _, tc := range []struct {
		name    string
		signal  func(t *testing.T) (take func())
		refuse  func(id string) func(*http.Request) bool
		failure string
	}{
		{"delivered as the handler stops, the rebalance failed",
			func(t *testing.T) func() { signalAtStop(t, syscall.SIGINT); return func() {} }, isNewChunk, "rebalancing failed"},
		{"taken as the rebalance fails", func(t *testing.T) func() { return signalTaken(t, syscall.SIGINT) }, isNewChunk,
			"rebalancing failed"},
		{"taken as the manifest's write is refused", func(t *testing.T) func() { return signalTaken(t, syscall.SIGINT) },
			isManifestPut, "the new chunks it wrote are deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, id := balanceUpload(t, e, "signal-fails-balance-2038", 2, 16*1024, 4, "STANDARD")
			before := e.keys(t, prefix)
			take := tc.signal(t)
			raceProxy(t, &raceStep{match: tc.refuse(id), serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
				take()
				refused(w)
			}, every: true})

			out, err := e.balance(t, prefix, id, nil, "--execute", "--yes")
			requireOwnFailure(t, err, out, "SIGINT", "the balance of "+id)
			assert.ErrorContains(t, err, tc.failure)
			assert.Equal(t, before, e.keys(t, prefix), "the manifest is as it was, and no new chunk is left")
		})
	}
}
