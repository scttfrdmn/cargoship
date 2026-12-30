package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// storedRun is the result of a run that stored data, and left it stored.
var storedRun = &pipeline.Result{StoredData: true}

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
	defer endBudgetHold(io.Discard, hold)

	_, err = enforceBudgetCaps(ctx, io.Discard, b, "b", "STANDARD", "us-east-1", load)
	var be *cost.BudgetExceededError
	require.ErrorAs(t, err, &be, "B's $0.90 on top of A's $0.90 in flight is over the $1 ceiling")
	assert.Contains(t, err.Error(), "1 upload in flight that another gate let through")
	assert.Len(t, heldUploads(t, store), 1, "a refused gate reserves nothing")

	endBudgetHold(io.Discard, hold)
	assert.Empty(t, heldUploads(t, store), "a release removes the reservation")
	require.NoError(t, enforceAndRelease(ctx, io.Discard, b, "b", "STANDARD", "us-east-1", load),
		"with A released and nothing recorded, B's $0.90 fits")
}

// TestEnforceBudgetCaps_AResumeReplacesTheReservationOfTheRunItResumes: a run
// that stopped with data stored left its reservation, named by its upload
// (nameBudgetHold), which doesn't count against its own resume, which names
// the same upload (budgetLoad.uploadID). A run that holds its reservation
// still, as one running on another host, or one that died within its
// expiry, is counted by its resume until the reservation lapses (#2880
// review, round 6), which errs high, for at most cost.ReservationTTL. A
// different upload counts either.
func TestEnforceBudgetCaps_AResumeReplacesTheReservationOfTheRunItResumes(t *testing.T) {
	store, load := sharedCeiling(t)
	ctx := context.Background()
	var at atomic.Int64 // the managers' clock, as one host's
	at.Store(time.Now().UnixNano())
	clocked := func() *cost.Manager {
		m := gateManager(t, store)
		m.SetAccrualClock(func() time.Time { return time.Unix(0, at.Load()).UTC() })
		return m
	}

	held, err := enforceBudgetCaps(ctx, io.Discard, clocked(), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, held, "upload-1")
	ranBudgetHold(io.Discard, held, storedRun, "") // it is storing
	require.Equal(t, []string{"upload-1"}, heldUploads(t, store))
	// The run goes on, or dies: its hold isn't ended while the test runs. The
	// release at the end only stops its renewals, which a dead process's
	// don't run.
	t.Cleanup(func() { _ = held.Release() })

	_, err = enforceBudgetCaps(ctx, io.Discard, clocked(), "a", "STANDARD", "us-east-1", load)
	var be *cost.BudgetExceededError
	require.ErrorAs(t, err, &be, "another upload counts the run's reservation")
	resumed := load
	resumed.uploadID = "upload-1"
	_, err = enforceBudgetCaps(ctx, io.Discard, clocked(), "a", "STANDARD", "us-east-1", resumed)
	require.ErrorAs(t, err, &be, "the resume of upload-1 counts the reservation of a run of it that may be running still")
	assert.Equal(t, []string{"upload-1"}, heldUploads(t, store), "and leaves it")

	at.Add(int64(cost.ReservationTTL + time.Second)) // the run died: its reservation lapses
	hold, err := enforceBudgetCaps(ctx, io.Discard, clocked(), "a", "STANDARD", "us-east-1", resumed)
	require.NoError(t, err, "once it lapses, the resume of upload-1 doesn't count it as well as its own")
	assert.Equal(t, []string{"upload-1"}, heldUploads(t, store), "the resume's reservation replaced the dead run's")
	ranBudgetHold(io.Discard, hold, storedRun, "")
	endBudgetHold(io.Discard, hold) // the resume stopped, with data stored: it leaves its reservation
	require.Equal(t, []string{"upload-1"}, heldUploads(t, store))

	again, err := enforceBudgetCaps(ctx, io.Discard, clocked(), "a", "STANDARD", "us-east-1", resumed)
	require.NoError(t, err, "a resume replaces a reservation its run left")
	assert.Equal(t, []string{"upload-1"}, heldUploads(t, store))
	again.Recorded(cost.UploadRecord{})
	endBudgetHold(io.Discard, again)
	assert.Empty(t, heldUploads(t, store))
}

// TestEndBudgetHold_LeavesWhatNoRecordCounts (#2880 review): a run that
// started storing and ended with no record of what it stored (a signal
// stopped it, it failed) leaves its reservation, named by its upload, so the
// next gate still counts it and names it, with the ways on. Releasing it as
// the command returned let that gate admit the budget again on top of data
// no record counted.
func TestEndBudgetHold_LeavesWhatNoRecordCounts(t *testing.T) {
	store, load := sharedCeiling(t)
	ctx := context.Background()
	hold, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, hold, "upload-7")
	ranBudgetHold(io.Discard, hold, storedRun, "") // it stored data
	var warn bytes.Buffer
	endBudgetHold(&warn, hold) // the run stopped: nothing recorded it
	assert.Equal(t, []string{"upload-7"}, heldUploads(t, store), "the reservation stays, named by its upload")
	assert.Contains(t, warn.String(), "upload upload-7 stored data that no record counts, so its budget reservation stays")
	assert.Contains(t, warn.String(), "`cargoship resume upload-7`")
	assert.Contains(t, warn.String(), "`cargoship budget release upload-7` removes the reservation")

	_, err = enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "b", "STANDARD", "us-east-1", load)
	var be *cost.BudgetExceededError
	require.ErrorAs(t, err, &be, "another upload's gate still counts it")
	assert.Contains(t, err.Error(), "upload upload-7 was left at")

	var out bytes.Buffer
	require.NoError(t, runBudgetRelease(ctx, &out, io.Discard, store, "upload-7"))
	assert.Contains(t, out.String(), "✅ Released upload upload-7's reservation (left by its run at ")
	assert.Empty(t, heldUploads(t, store))
	require.NoError(t, enforceAndRelease(ctx, io.Discard, gateManager(t, store), "b", "STANDARD", "us-east-1", load),
		"released, it no longer counts")
	assert.ErrorContains(t, runBudgetRelease(ctx, io.Discard, io.Discard, store, "upload-7"), "no budget reservation names upload-7")
}

// TestRecordCompletedCost_CountsTheHoldOnlyWhenItRecords (#2880 review):
// a run's reservation goes once its record is saved, and stays when the
// record is skipped (no project, no budget store) or fails.
func TestRecordCompletedCost_CountsTheHoldOnlyWhenItRecords(t *testing.T) {
	for name, tc := range map[string]struct {
		project string
		broken  bool // the store can't be read once the run is done
		want    costOutcome
	}{
		"recorded":                     {project: "a", want: costRecorded},
		"skipped: no project or store": {project: "", want: costUntracked},
		"failed":                       {project: "a", broken: true, want: costFailed},
	} {
		t.Run(name, func(t *testing.T) {
			store, load := sharedCeiling(t)
			ctx := context.Background()
			mgr := gateManager(t, store)
			hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			nameBudgetHold(io.Discard, hold, "upload-8")
			ranBudgetHold(io.Discard, hold, storedRun, "")
			if tc.broken {
				require.NoError(t, os.WriteFile(store, []byte("{not json"), 0o600))
			}
			got := recordCompletedCost(ctx, io.Discard, mgr, completedCost{projectID: tc.project, storageClass: "STANDARD",
				region: "us-east-1", uploadID: "upload-8", bytes: 1 << 20, stored: 1 << 20, objects: 1, hold: hold})
			require.Equal(t, tc.want, got)
			endBudgetHold(io.Discard, hold)
			if tc.want == costRecorded {
				assert.Empty(t, heldUploads(t, store), "its record counts it, so it goes")
			} else {
				assert.Equal(t, []string{"upload-8"}, heldUploads(t, store), "no record counts it, so it stays")
			}
		})
	}
}
