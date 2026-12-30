package cmd

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestBudgetRelease_AnUploadsReservationsAtTwoLocationsAreEachReleasedByItsOwnID
// is #3018 review, round 5, 1: A, a run of upload-9 at s3://bucket/p that
// S3 confirmed nothing of, leaves its reservation, and then B, a run of it
// given no location that stored data, leaves its own, which round 4 keeps
// beside A's, as one that records no location takes in none that records
// one. (Round 6: a later write of one that records a location takes in one
// that records none, so B's leaves after A's.) Their ways on, B's run's own
// warning and `budget status`, gave `budget release upload-9`, which
// removes both: the release one's checks allowed removed the other, its
// data counted nowhere. Each gives its own id now, and a release by the
// upload's id names each one it removed, by id and location.
func TestBudgetRelease_AnUploadsReservationsAtTwoLocationsAreEachReleasedByItsOwnID(t *testing.T) {
	store, load := sharedCeiling(t)
	load.sizeGB, load.uploadID = gibFor(0.2), "upload-9"
	ctx := context.Background()
	located := load
	located.location = "s3://bucket/p"
	a, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", located)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, a, "upload-9")
	ranBudgetHold(io.Discard, a, &pipeline.Result{SentUnanswered: true}, "s3://bucket/p")
	endBudgetHold(io.Discard, a)
	b, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, b, "upload-9")
	ranBudgetHold(io.Discard, b, storedRun, "")
	var own bytes.Buffer
	endBudgetHold(&own, b)

	held, err := gateManager(t, store).GateReservations("", true)
	require.NoError(t, err)
	require.Len(t, held, 2, "A's and B's: %v", held)
	status := captureStdout(t, func() { printGateReservations(held) })
	byUpload := "`" + cost.ReleaseCommand("upload-9") + "`"
	for name, text := range map[string]string{"B's run's own warning": own.String(), "budget status": status} {
		assert.Contains(t, text, "`"+cost.ReleaseCommand(b.ID())+"`", "%s: %s", name, text)
		assert.NotContains(t, text, byUpload, "%s: %s", name, text)
	}
	assert.Contains(t, status, "`"+cost.ReleaseCommand(a.ID())+"`", status)

	var out, warn bytes.Buffer
	require.NoError(t, runBudgetRelease(ctx, &out, &warn, store, "upload-9"))
	for _, want := range []string{"reservation " + a.ID() + " at s3://bucket/p", "reservation " + b.ID() + " with no location"} {
		assert.Contains(t, warn.String(), want, warn.String())
	}
}
