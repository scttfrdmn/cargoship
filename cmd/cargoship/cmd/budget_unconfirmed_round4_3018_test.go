package cmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestBudgetStatus_AnUnconfirmedReservationWithNoLocationDoesntSayS3ConfirmedNone
// is #3018 review, round 4, 3: `budget release`'s help says a first dry run
// that finds nothing releases only a reservation whose line says S3
// confirmed none of its chunks or files as stored, and the release refuses
// one that records no location, yet the lines of one that records none
// said it too. Only one that records its location says it now; one that
// records none says its URL is to be found, and not to release.
func TestBudgetStatus_AnUnconfirmedReservationWithNoLocationDoesntSayS3ConfirmedNone(t *testing.T) {
	store, load := sharedCeiling(t)
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, hold, "upload-9")
	ranBudgetHold(io.Discard, hold, &pipeline.Result{SentUnanswered: true}, "")
	require.Empty(t, hold.Location(), "it records no location")
	var warn bytes.Buffer
	endBudgetHold(&warn, hold)
	held, err := gateManager(t, store).GateReservations("", true)
	require.NoError(t, err)
	require.Len(t, held, 1)
	require.True(t, held[0].Unconfirmed)
	status := captureStdout(t, func() { printGateReservations(held) })
	for name, text := range map[string]string{"its run's own warning": warn.String(), "budget status": status} {
		assert.NotContains(t, text, unconfirmedMark, "%s: %s", name, text)
		assert.Contains(t, text, "that URL is wrong, or the upload is stored elsewhere: don't release", name)
	}
	assert.True(t, strings.Contains(status, "upload-9"), status)
}
