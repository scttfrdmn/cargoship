package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// heldUploads is the upload IDs (or "" for one not yet named) of the gate's
// reservations in the local budget store at store (#2880).
func heldUploads(t *testing.T, store string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(store), "budgets.reservations.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	var doc struct {
		Reservations []struct {
			UploadID string `json:"upload_id"`
		} `json:"reservations"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	held := []string{}
	for _, r := range doc.Reservations {
		held = append(held, r.UploadID)
	}
	return held
}

// sharedCeiling is a local budget store with a $1 global ceiling in a fixed
// window, and a load of about $0.90 in it: under the ceiling alone, over it
// twice.
func sharedCeiling(t *testing.T) (string, budgetLoad) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	store := filepath.Join(t.TempDir(), "budgets.json")
	usd := 1.0
	_, err := gateManager(t, store).UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: fixedWindow(-1, 30)})
	require.NoError(t, err)
	return store, budgetLoad{sizeGB: gibFor(0.90), objects: 1}
}

// TestEnforceBudgetCaps_TheSecondConcurrentUploadIsRefused is #2880's repro
// at the gate the commands call: two uploads on one store, each under the $1
// ceiling alone and over it together, gate before either records. The first
// reserves what it projects, so the second is refused; once the first is
// released, the second goes ahead.
func TestEnforceBudgetCaps_TheSecondConcurrentUploadIsRefused(t *testing.T) {
	store, load := sharedCeiling(t)
	ctx := context.Background()
	a, b := gateManager(t, store), gateManager(t, store)

	hold, err := enforceBudgetCaps(ctx, io.Discard, a, "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err, "A's $0.90 is under the $1 ceiling")
	require.NotNil(t, hold, "a gate with a cost budget reserves what it lets through")
	defer releaseBudgetHold(io.Discard, hold)

	_, err = enforceBudgetCaps(ctx, io.Discard, b, "b", "STANDARD", "us-east-1", load)
	var be *cost.BudgetExceededError
	require.ErrorAs(t, err, &be, "B's $0.90 on top of A's $0.90 in flight is over the $1 ceiling")
	assert.Contains(t, err.Error(), "1 upload in flight that another gate let through")
	assert.Len(t, heldUploads(t, store), 1, "a refused gate reserves nothing")

	releaseBudgetHold(io.Discard, hold)
	assert.Empty(t, heldUploads(t, store), "a release removes the reservation")
	require.NoError(t, enforceAndRelease(ctx, io.Discard, b, "b", "STANDARD", "us-east-1", load),
		"with A released and nothing recorded, B's $0.90 fits")
}

// TestEnforceBudgetCaps_AResumeReplacesTheReservationOfTheRunItResumes: a run
// that died holding a reservation, and named its upload (attachBudgetHold),
// doesn't count against its own resume, which names the same upload
// (budgetLoad.uploadID). A different upload still counts it.
func TestEnforceBudgetCaps_AResumeReplacesTheReservationOfTheRunItResumes(t *testing.T) {
	store, load := sharedCeiling(t)
	ctx := context.Background()

	died, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	attachBudgetHold(io.Discard, died, "upload-1")
	require.Equal(t, []string{"upload-1"}, heldUploads(t, store))
	// The run dies: its hold isn't released while the test runs. The release
	// at the end only stops its renewals, which a dead process's don't run.
	t.Cleanup(func() { _ = died.Release() })

	_, err = enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	var be *cost.BudgetExceededError
	require.ErrorAs(t, err, &be, "another upload counts the dead run's reservation until it expires")

	resumed := load
	resumed.uploadID = "upload-1"
	hold, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", resumed)
	require.NoError(t, err, "the resume of upload-1 doesn't count upload-1's reservation as well as its own")
	assert.Equal(t, []string{"upload-1"}, heldUploads(t, store), "the resume's reservation replaced the dead run's")
	releaseBudgetHold(io.Discard, hold)
	assert.Empty(t, heldUploads(t, store))
}
