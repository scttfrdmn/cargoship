package cmd

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #3004: a resume that finds no partial manifest in S3 falls back to a
// fresh run under the resume's ID (#1439), its hold storing from the gate,
// as the local state's CompletedBytes made it (resumedLoad). When that run
// failed, its fresh cleanup confirmed every delete (Cleaned) and removed the
// local resume state (ResumeStateRemoved), but ranBudgetHold returned on
// Cleaned before it marked the hold so. The reservation, left for the
// earlier runs' data, then said to resume the upload, which fails with no
// state, at s3://BUCKET/PREFIX, though the run knew its location.

func TestRanBudgetHold_ACleanedFallbackResumeMarksItsStateRemoved(t *testing.T) {
	store, load := sharedCeiling(t)
	mgr := gateManager(t, store)
	load = resumedLoad(load, &resume.UploadState{UploadID: "upload-9", StartTime: time.Now().Add(-time.Hour),
		CompletedBytes: 1 << 20, CompletedFiles: 1})
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, mgr, "", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	require.NotNil(t, hold)
	nameBudgetHold(io.Discard, hold, "upload-9")

	ranBudgetHold(io.Discard, hold, &pipeline.Result{StoredData: true, Cleaned: true, ResumeStateRemoved: true}, "s3://b/p")
	var warn bytes.Buffer
	endBudgetHold(&warn, hold)

	assert.Equal(t, []string{"upload-9"}, heldUploads(t, store), "the earlier runs' data may remain, so it is left")
	assert.True(t, hold.StateRemoved(), "its cleanup removed its resume state")
	assert.Equal(t, "s3://b/p", hold.Location())
	assert.NotContains(t, warn.String(), "cargoship resume upload-9", "no resume can finish it")
	assert.Contains(t, warn.String(), "Its failure's cleanup removed its resume state, so no resume can finish it.")
	assert.Contains(t, warn.String(), "`cargoship delete s3://b/p/uploads/upload-9 --dry-run`")
	assert.NotContains(t, warn.String(), "s3://BUCKET/PREFIX")

	held, err := gateManager(t, store).GateReservations("", true)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.True(t, held[0].StateRemoved, "later refusals give the same ways on")
	assert.Equal(t, "s3://b/p", held[0].Location)
}

// TestRanBudgetHold_ACleanedFreshRunReleasesItsHold: a fresh run whose
// cleanup removed its state and confirmed every delete stored nothing that
// remains, and held nothing before the gate: its hold is released, marked
// or not.
func TestRanBudgetHold_ACleanedFreshRunReleasesItsHold(t *testing.T) {
	store, load := sharedCeiling(t)
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, hold, "upload-8")
	ranBudgetHold(io.Discard, hold, &pipeline.Result{StoredData: true, Cleaned: true, ResumeStateRemoved: true}, "s3://b/p")
	var warn bytes.Buffer
	endBudgetHold(&warn, hold)
	assert.Empty(t, heldUploads(t, store))
	assert.Empty(t, warn.String())
}
