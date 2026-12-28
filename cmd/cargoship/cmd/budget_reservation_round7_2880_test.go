package cmd

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 7: `budget release <upload-id>` removed every
// reservation naming the upload, a running resume's among them, which
// counts what the upload stored.

func TestBudgetRelease_AnUploadsIDKeepsTheReservationARunHolds(t *testing.T) {
	store, load := sharedCeiling(t)
	ctx := context.Background()
	stopped, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, stopped, "upload-5")
	ranBudgetHold(io.Discard, stopped, storedRun, "")
	endBudgetHold(io.Discard, stopped)
	require.Equal(t, []string{"upload-5"}, heldUploads(t, store), "the stopped run left it")

	// A resume of it, still running, replaces it with one it holds.
	resumed := load
	resumed.uploadID = "upload-5"
	running, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", resumed)
	require.NoError(t, err)
	defer func() { _ = running.Release() }()
	require.Equal(t, []string{"upload-5"}, heldUploads(t, store))

	stdout, stderr, err := runSplit(t, "budget", "release", "upload-5", "--store", store)
	require.Error(t, err, "it released nothing")
	assert.Contains(t, err.Error(), "a run still holds each one")
	assert.Contains(t, stderr, "Kept upload upload-5's reservation "+running.ID()+": a run on ")
	assert.Contains(t, stderr, "`cargoship budget release "+running.ID()+"` removes it all the same")
	assert.NotContains(t, stdout, "Released")
	assert.Equal(t, []string{"upload-5"}, heldUploads(t, store), "the running resume's reservation stays")

	stdout, stderr, err = runSplit(t, "budget", "release", running.ID(), "--store", store)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "Released upload upload-5's reservation (held by its run")
	assert.Empty(t, heldUploads(t, store), "its own id removes it")
}
