package cmd

import (
	"context"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_AStateThatNamesNoBucketIsRefusedBeforeItsGate is #3018
// review, round 5, 3: a resume's gate records where the upload is stored
// from its state's bucket and prefix, and a gate that records no location
// no longer replaces the reservation the upload's run left at one, so a
// resume of a state that names no bucket would count that one beside its
// own. Every state an upload saves records its bucket (#119), so only a
// damaged or edited one names none, and it can't say where the upload is
// stored, which the resume stores the rest beside: it is refused, before
// its gate, and the left reservation is as it was.
func TestResume_AStateThatNamesNoBucketIsRefusedBeforeItsGate(t *testing.T) {
	home := unparseableConfigHome(t, "")
	store := filepath.Join(home, "budgets.json")
	usd := 1.0
	_, err := gateManager(t, store).UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: fixedWindow(-1, 30)})
	require.NoError(t, err)
	load := budgetLoad{sizeGB: gibFor(0.2), objects: 1, uploadID: "upload-9", location: "s3://bucket/p"}
	left, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, left, "upload-9")
	ranBudgetHold(io.Discard, left, storedRun, "s3://bucket/p")
	endBudgetHold(io.Discard, left)
	require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: "upload-9", StartTime: time.Now(), LastSave: time.Now(),
		SourceDir: t.TempDir(), Region: "us-east-1", StorageClass: "STANDARD", Settings: &resume.UploadSettings{}}))

	out, err := runRootAll(t, "resume", "upload-9")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "its local resume state names no bucket", err.Error())
	assert.NotContains(t, out, "budget check", "refused before its gate: %s", out)
	held, err := gateManager(t, store).GateReservations("", true)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, left.ID(), held[0].ID)
	assert.Equal(t, "s3://bucket/p", held[0].Location)
}
