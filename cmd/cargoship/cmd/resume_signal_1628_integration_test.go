//go:build integration && unix

package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeCmd_StopsOnASignal pins #1628's second low, its other half:
// `cargoship resume` ran on context.Background() with no signal handling, so
// Ctrl-C or SIGTERM killed it mid-run, without the checkpoint an upload saves
// when it is stopped (#1244). It now stops as upload does: the state is kept,
// and it exits 143 for SIGTERM, naming the command that continues it.
func TestResumeCmd_StopsOnASignal(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "resume-signal-1628"
	id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
	e.interruptedPipelineUpload(t, src, prefix, id, "")
	held := make(chan struct{}, 1)
	useEndpoint(t, chunkProxy(t, func(w http.ResponseWriter, r *http.Request) bool {
		// Read first: the server sees the client go only once the body is read.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "cargoship-test 1628: the chunk body could not be read", http.StatusInternalServerError) // not an empty 200
			return true
		}
		select {
		case held <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done(): // the resume gave up on it
			return true
		case <-time.After(20 * time.Second): // nothing gave up on it: let it through
			r.Body = io.NopCloser(bytes.NewReader(body))
			return false
		}
	}))
	// Without this, a SIGTERM that nothing else handles ends the test binary.
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)

	done := make(chan error, 1)
	go func() {
		_, err := runResumeCmd(t, id)
		done <- err
	}()
	select {
	case <-held:
	case <-time.After(60 * time.Second):
		t.Fatal("the resume never wrote a chunk")
	}
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	var err error
	select {
	case err = <-done:
	case <-time.After(90 * time.Second):
		t.Fatal("the resume did not return after SIGTERM")
	}
	require.Error(t, err, "a resume stopped by SIGTERM must say so")
	assert.Equal(t, ExitTerminated, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "cargoship resume "+id)
	_, serr := resume.LoadState(id)
	assert.NoError(t, serr, "the state is kept, so the upload can be resumed")
}

// TestUploadResume_AutoTierAfterAResumeOfAnOldState pins the path #1628's
// review asked about: a state saved before #1011 recorded the settings (no
// Settings), resumed once with `upload --resume --auto-tier` and interrupted
// again, then resumed with --auto-tier once more. The second resume must
// not read the state as an upload started without --auto-tier. It doesn't:
// a resumed run saves no local state of its own (ResumeMode leaves
// EnableLocalState off), so the state stays as the upload saved it, with no
// settings, which isn't checked for --auto-tier.
func TestUploadResume_AutoTierAfterAResumeOfAnOldState(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "resume-old-state-1628"
	id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.TierSelector = &pipeline.StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard,
			HotDays: 30, ColdDays: 90, ArchiveDays: 180, MaxTier: types.StorageClassStandardIa, FallbackToMtime: true}
	})
	old, err := resume.LoadState(id)
	require.NoError(t, err)
	old.Settings = nil // as saved before #1011
	require.NoError(t, resume.SaveState(old))

	// Resume it once and stop that run with SIGTERM at its first chunk write.
	held := make(chan struct{}, 1)
	useEndpoint(t, chunkProxy(t, func(w http.ResponseWriter, r *http.Request) bool {
		// Read first: the server sees the client go only once the body is read.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "cargoship-test 1628: the chunk body could not be read", http.StatusInternalServerError) // not an empty 200
			return true
		}
		select {
		case held <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done(): // the upload gave up on it
			return true
		case <-time.After(20 * time.Second): // nothing gave up on it: let it through
			r.Body = io.NopCloser(bytes.NewReader(body))
			return false
		}
	}))
	// Without this, a SIGTERM that nothing else handles ends the test binary.
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)
	args := []string{"--resume", "--auto-tier", "--tier-max", "STANDARD_IA"}
	done := make(chan error, 1)
	go func() {
		_, err := e.upload(t, src, prefix, args...)
		done <- err
	}()
	select {
	case <-held:
	case <-time.After(60 * time.Second):
		t.Fatal("the resume never wrote a chunk")
	}
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	select {
	case err = <-done:
	case <-time.After(90 * time.Second):
		t.Fatal("the resume did not return after SIGTERM")
	}
	var interrupted *InterruptedError
	require.True(t, errors.As(err, &interrupted), "want an interrupted resume: %v", err)

	st, err := resume.LoadState(id)
	require.NoError(t, err)
	assert.Nil(t, st.Settings, "a resumed run keeps the state it resumed as it was: no settings, not empty ones")

	useEndpoint(t, substrateURL)
	out, err := e.upload(t, src, prefix, args...)
	require.NoError(t, err, "a second --auto-tier resume of it is no change of --auto-tier: %s", out)
}
