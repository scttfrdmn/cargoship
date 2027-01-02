//go:build integration && unix

package cmd

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUpload_ASignalBeforeItsFirstWrite_2392 pins #2392 item 1, #2314
// review's item 1 for upload and create upload: a signal that lands before
// the run's first write, as the pipeline checks that its upload ID is
// unused, was reported as resumable, "run the same command with --resume to
// continue it", though no resume state was saved, so the --resume found
// nothing to continue. The run says nothing is kept, and that running the
// command again is all it takes.
func TestUpload_ASignalBeforeItsFirstWrite_2392(t *testing.T) {
	const prefix = "upload-signal-first-write-2392"
	nothingKept := func(id string) string {
		return "upload " + id + " interrupted by SIGTERM before it stored anything: nothing is kept and no " +
			"resume state was saved, so running the same command again is all it takes"
	}
	for _, tc := range []struct {
		name string
		run  func(e *uploadEmulator, t *testing.T, src string, more []string) (string, error)
		more int // SOURCE_DIRs after src
		want func(id, src string) string
	}{
		{"upload", func(e *uploadEmulator, t *testing.T, src string, _ []string) (string, error) {
			return e.upload(t, src, prefix)
		}, 0, func(id, _ string) string { return nothingKept(id) }},
		{"create upload", func(e *uploadEmulator, t *testing.T, src string, _ []string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix)
		}, 0, func(id, _ string) string { return nothingKept(id) }},
		{"create upload of two directories", func(e *uploadEmulator, t *testing.T, src string, more []string) (string, error) {
			return e.createUpload(t, append(append([]string{src}, more...), "--prefix", prefix)...)
		}, 1, func(id, src string) string {
			return "upload " + id + " of " + src + " interrupted by SIGTERM before it stored anything: nothing is " +
				"kept and no resume state was saved, so uploading " + src + " again is all it takes"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2392 a\n", "b.txt": "cargoship-test 2392 b\n"})
			var more []string
			for range tc.more {
				more = append(more, smallTree(t))
			}
			endpoint, held := heldUploadIDCheck(t, prefix)
			useEndpoint(t, endpoint)
			// Without this, a signal nothing else handles ends the test binary.
			keep := make(chan os.Signal, 1)
			signal.Notify(keep, syscall.SIGTERM)
			defer signal.Stop(keep)

			done := make(chan signalledRun, 1)
			go func() {
				out, err := tc.run(e, t, src, more)
				done <- signalledRun{out: out, err: err}
			}()
			select {
			case <-held:
			case <-time.After(60 * time.Second):
				t.Fatal("the run never checked its upload ID")
			}
			require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
			var r signalledRun
			select {
			case r = <-done:
			case <-time.After(60 * time.Second):
				t.Fatal("the run did not return after SIGTERM")
			}

			require.Error(t, r.err, r.out)
			assert.Equal(t, ExitTerminated, ExitCode(r.err), "%v", r.err)
			var stopped *InterruptedError
			require.True(t, errors.As(r.err, &stopped), "%v", r.err)
			require.NotEmpty(t, stopped.UploadID)
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(stopped.UploadID, io.Discard) })
			assert.ErrorContains(t, r.err, tc.want(stopped.UploadID, src))
			// "Not started (upload without --resume): …" names the other directory.
			assert.NotContains(t, r.err.Error(), "with --resume", "there is nothing to resume")
			assert.False(t, resume.StateExists(stopped.UploadID), "no resume state is saved")
			useEndpoint(t, substrateURL)
			assert.Empty(t, e.keys(t, prefix), "nothing is stored")
		})
	}
}
