//go:build integration && unix

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateUpload_ASignalLeavesTheBudgetReservationForItsResume (#2880
// review): an upload that the budget gate let through and a SIGINT then
// stopped stored data that no record counts. Its reservation stays, named by
// its upload, so other gates keep counting it: releasing it as the run
// exited let another gate admit the budget again on top of what it stored.
// `create upload --resume` replaces it, records the whole upload, and
// releases it.
func TestCreateUpload_ASignalLeavesTheBudgetReservationForItsResume(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "resv", "--cost", "1000")
	src := interruptedSource(t)
	const prefix = "create-signal-2880"
	args := []string{src, "--prefix", prefix, "--project", "resv"}
	h := holdChunks(t)
	useEndpoint(t, h.url)

	s := e.interruptCreate(t, h, prefix, args...)
	require.Error(t, s.err, "a run stopped by SIGINT must say so: %s", s.out)
	assert.Equal(t, ExitInterrupted, ExitCode(s.err), "%v", s.err)
	assert.Equal(t, []string{s.id}, heldUploads(t, storeOf(t)), "the stopped run's reservation stays, named by its upload")
	assert.Contains(t, s.out, "upload "+s.id+" stored data that no record counts, so its budget reservation stays")

	e.resumeCreate(t, prefix, s, args...)
	requireReleased(t, "the resume that recorded the upload")
}
