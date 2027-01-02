//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #3004: two ways a left reservation said to resume an upload whose local
// resume state was gone, with `cargoship resume ID`, which then fails with
// "failed to load upload state": a fallback resume (#1439) whose failure's
// cleanup removed the state, and `cargoship resume clean`, which removes a
// state 24 hours old by default while the reservation lasts 7 days (F9).

// useEitherBudgetStore points the budget store at a fresh local file, or,
// with s3Store, at a fresh s3:// store in e's bucket.
func useEitherBudgetStore(t *testing.T, e *uploadEmulator, s3Store bool) {
	t.Helper()
	if s3Store {
		useS3BudgetStore(t, e)
		return
	}
	useBudgetStore(t)
}

// heldReservationOf is the budget gate's reservation of upload id in the
// test's budget store, local or S3.
func heldReservationOf(t *testing.T, id string) cost.GateReservation {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	held, err := mgr.GateReservations("", true)
	require.NoError(t, err)
	for _, r := range held {
		if r.UploadID == id {
			return r
		}
	}
	require.FailNow(t, "no reservation of the upload", id)
	return cost.GateReservation{}
}

// unfinishedState saves a local resume state of upload id, of src to
// prefix in e's bucket, that its runs stored part of, started at start.
func unfinishedState(t *testing.T, e *uploadEmulator, id, src, prefix string, start time.Time) {
	t.Helper()
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	require.NoError(t, resume.SaveState(&resume.UploadState{
		UploadID: id, StartTime: start, LastSave: start,
		SourceDir: abs, Bucket: e.bucket, Prefix: manifest.NormalizePrefix(prefix), Region: testRegion,
		ShardCount: 4, TotalFiles: 12, CompletedFiles: 1, CompletedBytes: 1 << 20,
		Settings: &resume.UploadSettings{FileChecksums: true, TransferMode: resume.TransferModeChunked},
	}))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
}

// leaveStoppedRun is leaveReservation on the test's budget store, local or
// S3: a reservation of upload id that a stopped run on this host left,
// holding data it stored.
func leaveStoppedRun(t *testing.T, id string) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, mgr, "", "STANDARD", testRegion,
		budgetLoad{sizeGB: 0.001, objects: 1})
	require.NoError(t, err)
	nameBudgetHold(io.Discard, hold, id)
	ranBudgetHold(io.Discard, hold, storedRun, "")
	endBudgetHold(io.Discard, hold)
	heldReservationOf(t, id)
}

func TestAFallbackResumeWhoseCleanupRemovedItsState_IsNotToldToResume(t *testing.T) {
	for _, s3Store := range []bool{false, true} {
		t.Run(fmt.Sprintf("S3 store %v", s3Store), func(t *testing.T) {
			e := newUploadEmulator(t)
			useEitherBudgetStore(t, e, s3Store)
			runBudgetCmd(t, "set", "--global", "--cost", "1000")
			prefix := fmt.Sprintf("state-removed-3004-%v", s3Store)
			src := randomSource(t, 12, 1<<20)
			id := fmt.Sprintf("20261229-%016x", time.Now().UnixNano())
			// Its state says its runs stored part of it, and S3 holds no
			// partial manifest of it: the resume falls back to a fresh run
			// under its id (#1439), whose every chunk write S3 refuses.
			unfinishedState(t, e, id, src, prefix, time.Now().Add(-time.Hour))
			useEndpoint(t, refusingProxy(t, isChunkWrite))

			out, err := gatedUpload(t, e, src, prefix, "--resume", "--direct-upload=false")
			require.Error(t, err, out)
			require.False(t, resume.StateExists(id), "the fresh run's failure cleanup removed the state")
			location := cost.UploadLocation(e.bucket, prefix)
			t.Run("the run's warning", func(t *testing.T) { waysOnWithNoState(t, out, location, id) })
			r := heldReservationOf(t, id)
			assert.True(t, r.StateRemoved, "the earlier runs' data may remain, and no resume can finish it")
			assert.Equal(t, location, r.Location)
			t.Run("another host's gate", func(t *testing.T) {
				runBudgetCmd(t, "set", "--global", "--cost", "0.000001")
				mgr, err := loadCostManager(context.Background())
				require.NoError(t, err)
				_, err = enforceBudgetCaps(context.Background(), io.Discard, mgr, "", "STANDARD", testRegion,
					budgetLoad{sizeGB: 1, objects: 1})
				var be *cost.BudgetExceededError
				require.ErrorAs(t, err, &be)
				waysOnWithNoState(t, err.Error(), location, id)
			})
		})
	}
}

func TestResumeClean_MarksTheReservationsOfTheStatesItRemoved(t *testing.T) {
	for _, c := range []struct {
		name  string
		clean func(id string) []string
	}{
		{"resume clean ID", func(id string) []string { return []string{"clean", id} }},
		{"resume clean, of states 24 hours old", func(string) []string { return []string{"clean"} }},
	} {
		for _, s3Store := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, S3 store %v", c.name, s3Store), func(t *testing.T) {
				e := newUploadEmulator(t)
				useEitherBudgetStore(t, e, s3Store)
				runBudgetCmd(t, "set", "--global", "--cost", "1000")
				id := fmt.Sprintf("20261229-%016x", time.Now().UnixNano())
				unfinishedState(t, e, id, t.TempDir(), "clean-3004", time.Now().Add(-48*time.Hour))
				leaveStoppedRun(t, id) // its stopped run's, on this host
				require.False(t, heldReservationOf(t, id).StateRemoved)

				out, err := runOut(t, NewResumeCmd(), c.clean(id)...)
				require.NoError(t, err, out)
				require.False(t, resume.StateExists(id))
				assert.Contains(t, out, "upload "+id+"'s budget reservation holds data a stopped run of it stored that no "+
					"record counts, and with its resume state removed, no resume can finish it")
				r := heldReservationOf(t, id)
				assert.True(t, r.StateRemoved, "no resume can finish it now")
				// #3046 review: and it names where the state said the upload
				// is stored, so its ways on give the upload's own URL.
				assert.Equal(t, cost.UploadLocation(e.bucket, "clean-3004"), r.Location)

				runBudgetCmd(t, "set", "--global", "--cost", "0.000001")
				mgr, err := loadCostManager(context.Background())
				require.NoError(t, err)
				_, err = enforceBudgetCaps(context.Background(), io.Discard, mgr, "", "STANDARD", testRegion,
					budgetLoad{sizeGB: 1, objects: 1})
				var be *cost.BudgetExceededError
				require.ErrorAs(t, err, &be)
				assert.NotContains(t, err.Error(), "cargoship resume "+id, "the resume would fail with no state")
				assert.Contains(t, err.Error(), "removed its resume state, so no resume can finish it")
			})
		}
	}
}

// TestResumeClean_KeepsTheStateWhenItsReservationCantBeMarked is the #3046
// review's: a mark that failed, the budget store unreachable, still
// removed the state and exited 0, so the reservation went on saying to
// resume an upload no resume could finish. The mark is made first now,
// and the state removed only once it is: a mark that fails keeps the state
// and fails the command, saying so.
func TestResumeClean_KeepsTheStateWhenItsReservationCantBeMarked(t *testing.T) {
	for _, c := range []struct {
		name  string
		clean func(id string) []string
	}{
		{"resume clean ID", func(id string) []string { return []string{"clean", id} }},
		{"resume clean, of states 24 hours old", func(string) []string { return []string{"clean"} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			storePrefix := useS3BudgetStore(t, e)
			runBudgetCmd(t, "set", "--global", "--cost", "1000")
			id := fmt.Sprintf("20261229-%016x", time.Now().UnixNano())
			unfinishedState(t, e, id, t.TempDir(), "clean-3046", time.Now().Add(-48*time.Hour))
			leaveStoppedRun(t, id)

			// The budget store can't be reached.
			useEndpoint(t, refusingProxy(t, func(r *http.Request) bool { return strings.Contains(r.URL.Path, storePrefix) }))
			out, err := runOut(t, NewResumeCmd(), c.clean(id)...)
			require.Error(t, err, out)
			assert.True(t, resume.StateExists(id), "kept, as its reservation still says to resume it")
			assert.Contains(t, err.Error(), "kept")
			assert.Contains(t, err.Error(), id)
			assert.Contains(t, err.Error(), "couldn't be marked as having no resume state")
		})
	}
}
