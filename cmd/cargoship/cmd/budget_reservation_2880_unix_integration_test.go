//go:build integration && unix

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateUpload_ASignalReleasesTheBudgetReservation (#2880): an upload
// that the budget gate let through and a SIGINT then stopped releases its
// reservation as it exits, so other gates stop counting it at once, not
// when it expires.
func TestCreateUpload_ASignalReleasesTheBudgetReservation(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "resv", "--cost", "1000")
	src := interruptedSource(t)
	const prefix = "create-signal-2880"
	h := holdChunks(t)
	useEndpoint(t, h.url)

	s := e.interruptCreate(t, h, prefix, src, "--prefix", prefix, "--project", "resv")
	require.Error(t, s.err, "a run stopped by SIGINT must say so: %s", s.out)
	assert.Equal(t, ExitInterrupted, ExitCode(s.err), "%v", s.err)
	requireReleased(t, "a create upload stopped by SIGINT")
}
