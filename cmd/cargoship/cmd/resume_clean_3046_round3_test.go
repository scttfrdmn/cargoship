package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #3046 review, round 3: `resume clean` marks the reservations of the
// unfinished states it removes as ones no resume can finish (#3004, F9).
// These pin what round 2 left: a mark that outlived a removal that failed,
// a stopped or held reservation whose state was removed all the same, a
// host name that couldn't be had, a state that records no project, and a
// state on the age's boundary.

// cleanStore is a local budget store, under a global cost budget, that the
// test's commands use, priced from the table.
func cleanStore(t *testing.T) string {
	t.Helper()
	store, _ := windowStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1")
	usd := 1000.0
	_, err := gateManager(t, store).UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: &usd})
	require.NoError(t, err)
	return store
}

// cleanID is an upload ID of the test's own.
// cleanID is a new upload ID. It is random, not the time, as two taken in a
// row on Windows' coarse clock are the same.
func cleanID() string { return "20261230-" + rand.Text() }

// savedState saves an unfinished local resume state of upload id, of
// s3://b/p, in project ("" records none), started at start.
func savedState(t *testing.T, id, project string, start time.Time) {
	t.Helper()
	require.NoError(t, resume.SaveState(&resume.UploadState{
		UploadID: id, StartTime: start, LastSave: start, Bucket: "b", Prefix: "p", Region: "us-east-1",
		TotalFiles: 2, CompletedFiles: 1, CompletedBytes: 1 << 20,
		Settings: &resume.UploadSettings{ProjectID: project, TransferMode: resume.TransferModeChunked},
	}))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
}

// heldRun is the gate's hold of upload id, in project, on store, whose run
// stored data and still holds it.
func heldRun(t *testing.T, store, id, project string) *cost.BudgetHold {
	t.Helper()
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), project, "STANDARD", "us-east-1",
		budgetLoad{sizeGB: 0.001, objects: 1})
	require.NoError(t, err)
	require.NotNil(t, hold)
	nameBudgetHold(io.Discard, hold, id)
	ranBudgetHold(io.Discard, hold, storedRun, "")
	return hold
}

// leftRun is heldRun's, left as its run stopped: a reservation of the
// upload that no record counts.
func leftRun(t *testing.T, store, id, project string) {
	t.Helper()
	endBudgetHold(io.Discard, heldRun(t, store, id, project))
}

// reservationsFile is store's reservations, a local store's sibling.
func reservationsFile(store string) string {
	return filepath.Join(filepath.Dir(store), "budgets.reservations.json")
}

// stoppedRun puts in store a reservation of upload id, in project, that a
// run on this host holds and stopped renewing, kept for the data it
// stored: its run died, or can't reach the store.
func stoppedRun(t *testing.T, store, id, project string) {
	t.Helper()
	hold := heldRun(t, store, id, project)
	data, err := os.ReadFile(reservationsFile(store)) //nolint:gosec // test-owned temp path
	require.NoError(t, err)
	endBudgetHold(io.Discard, hold)
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &doc))
	var rs []map[string]any
	require.NoError(t, json.Unmarshal(doc["reservations"], &rs))
	for _, r := range rs {
		if r["upload_id"] == id {
			made := time.Now().UTC().Add(-10 * time.Minute)
			r["made"], r["stored"] = made, made
			r["expires"] = made.Add(time.Minute)
			r["keep"] = made.Add(cost.LeftReservationTTL)
		}
	}
	doc["reservations"], err = json.Marshal(rs)
	require.NoError(t, err)
	data, err = json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(reservationsFile(store), data, 0o600))
}

// reservationsOf is store's reservations of upload id, as the gate reads
// them.
func reservationsOf(t *testing.T, store, id string) []cost.GateReservation {
	t.Helper()
	all, err := gateManager(t, store).GateReservations("", true)
	require.NoError(t, err)
	var of []cost.GateReservation
	for _, r := range all {
		if r.UploadID == id {
			of = append(of, r)
		}
	}
	return of
}

// markedOf reports whether any of store's reservations of upload id is
// marked as one whose resume state is gone.
func markedOf(t *testing.T, store, id string) bool {
	t.Helper()
	for _, r := range reservationsOf(t, store, id) {
		if r.StateRemoved {
			return true
		}
	}
	return false
}

// cleanOld is `resume clean --older-than maxAge`'s clean, with hostname.
func cleanOld(hostname func() (string, error), maxAge time.Duration) (string, int, error) {
	var warn bytes.Buffer
	n, err := cleanOldStates(context.Background(), &warn, hostname, cleanLock, maxAge)
	return warn.String(), n, err
}

// TestResumeClean_KeepsTheStateOfAReservationItsRunHolds is the review's
// second: a run that crashed leaves its reservation held, not left, and
// kept for what it stored, saying to resume the upload, which is the most
// common reason to. Round 2 rightly didn't mark it, as its run may still be
// storing, but removed the state all the same, and the resume it says to
// run then fails. The state is kept now, and a warning names the
// reservation, that its run may be running or have crashed, and the way to
// remove the state on purpose.
func TestResumeClean_KeepsTheStateOfAReservationItsRunHolds(t *testing.T) {
	for name, put := range map[string]func(t *testing.T, store, id string) func(){
		"held": func(t *testing.T, store, id string) func() {
			h := heldRun(t, store, id, "")
			return func() { endBudgetHold(io.Discard, h) }
		},
		"stopped": func(t *testing.T, store, id string) func() { stoppedRun(t, store, id, ""); return func() {} },
	} {
		t.Run(name, func(t *testing.T) {
			for _, form := range []string{"resume clean ID", "resume clean"} {
				t.Run(form, func(t *testing.T) {
					store := cleanStore(t)
					id := cleanID()
					savedState(t, id, "", time.Now().Add(-48*time.Hour))
					defer put(t, store, id)()
					held := reservationsOf(t, store, id)
					require.Len(t, held, 1)

					var out, warn bytes.Buffer
					var err error
					if form == "resume clean ID" {
						err = cleanUploadState(context.Background(), &out, &warn, os.Hostname, cleanLock, id, false)
						require.Error(t, err, "the state it was asked to remove is kept")
					} else {
						var w string
						w, _, err = cleanOld(os.Hostname, 24*time.Hour)
						warn.WriteString(w)
						require.NoError(t, err, "a clean of every old state keeps this one, and says why")
					}
					said := warn.String()
					if err != nil {
						said += err.Error()
					}
					assert.True(t, resume.StateExists(id), "kept: its reservation says to resume it")
					assert.False(t, markedOf(t, store, id))
					assert.Contains(t, said, held[0].ID, "names the reservation")
					assert.Contains(t, said, "may still be running, or may have crashed")
					assert.Contains(t, said, "cargoship resume "+id)
					assert.Contains(t, said, "cargoship budget release "+id)
				})
			}
		})
	}
}

// TestResumeClean_FailsWithoutAHostName is the review's third: with no
// host name, nothing is this host's to mark, and the states were removed
// all the same, exit 0, their reservations saying to resume them.
func TestResumeClean_FailsWithoutAHostName(t *testing.T) {
	for name, hostname := range map[string]func() (string, error){
		"an error": func() (string, error) { return "", errors.New("no host name") },
		"empty":    func() (string, error) { return "", nil },
	} {
		t.Run(name, func(t *testing.T) {
			store := cleanStore(t)
			one, two := cleanID(), cleanID()
			savedState(t, one, "", time.Now().Add(-48*time.Hour))
			savedState(t, two, "", time.Now().Add(-48*time.Hour))
			leftRun(t, store, one, "")
			leftRun(t, store, two, "")

			err := cleanUploadState(context.Background(), io.Discard, io.Discard, hostname, cleanLock, one, false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "host name")
			assert.True(t, resume.StateExists(one), "kept, as its reservation still says to resume it")

			_, _, err = cleanOld(hostname, 24*time.Hour)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "host name")
			assert.True(t, resume.StateExists(one))
			assert.True(t, resume.StateExists(two))
		})
	}
}

// TestResumeClean_MarksAReservationOfAStateThatRecordsNoProject is the
// review's fourth: a state that records the upload's settings but no
// project, as one resumed with --project X is, matched no reservation in
// project X, which then went on saying to resume it once the state was
// removed. A state with no project matches on upload, host and location.
func TestResumeClean_MarksAReservationOfAStateThatRecordsNoProject(t *testing.T) {
	store := cleanStore(t)
	id := cleanID()
	savedState(t, id, "", time.Now().Add(-48*time.Hour))
	leftRun(t, store, id, "x")
	require.NoError(t, cleanUploadState(context.Background(), io.Discard, io.Discard, os.Hostname, cleanLock, id, false))
	assert.False(t, resume.StateExists(id))
	assert.True(t, markedOf(t, store, id), "its reservation in project x, of the state's upload, on this host")
}

// TestResumeClean_MarksExactlyTheStatesItRemoves is the review's fifth:
// the states clean marked and the ones it removed were chosen at two
// times, so a state that came of age between the two was removed without
// its reservation being marked. Here the time between them is stretched,
// by a host name slow to be had, across a state's age.
func TestResumeClean_MarksExactlyTheStatesItRemoves(t *testing.T) {
	store := cleanStore(t)
	id, old := cleanID(), cleanID()
	const age = time.Hour
	savedState(t, old, "", time.Now().Add(-48*time.Hour)) // so there is one to mark, and the host name is asked for
	leftRun(t, store, old, "")
	leftRun(t, store, id, "")
	savedState(t, id, "", time.Now().Add(-age+700*time.Millisecond))
	slow := func() (string, error) {
		time.Sleep(1500 * time.Millisecond)
		return os.Hostname()
	}
	_, _, err := cleanOld(slow, age)
	require.NoError(t, err)
	removed, marked := !resume.StateExists(id), markedOf(t, store, id)
	assert.False(t, resume.StateExists(old))
	assert.True(t, markedOf(t, store, old))
	assert.Equal(t, removed, marked, "removed only with its reservation marked, and marked only once removed (removed %v, marked %v)",
		removed, marked)
}
