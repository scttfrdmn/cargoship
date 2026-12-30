package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #2988 review, round 2: `budget status` said a reservation that can't be
// counted was removed by its id "and only it", where its release removed
// every reservation with that id, a running upload's countable twin among
// them; and a reservation whose id another's is too wasn't named at all.

// ownDeleteWaysFor is a run's own warning of how to delete what upload id
// stored under location ("" for none recorded), which no resume can
// finish: the dry run, and the delete of what it lists, after, #3067,
// where to find a location that isn't recorded.
func ownDeleteWaysFor(location, id string) string {
	lead, url := ownWhereFirst(location, id)
	return "To delete what it stored: " + lead + "`cargoship delete " + url + " --dry-run` lists what S3 holds of it; " +
		"delete that " + deleteRestFor(url, id)
}

// resumableOwnDeleteWaysFor is ownDeleteWaysFor of a run whose warning
// names the resume that finishes it, which may have completed it, and
// recorded it, by the time the delete is run: the dry run tells (#3067).
func resumableOwnDeleteWaysFor(location, id string) string {
	lead, url := ownWhereFirst(location, id)
	return "To delete what it stored: " + lead + "`cargoship delete " + url + " --dry-run` lists what S3 holds of it, and " +
		"deletes nothing. If it says `Will delete upload: " + id + "`, it read the upload's final manifest, so a resume " +
		"completed it: don't delete it, as that resume's record counts it, or its own warning says how to record it. A " +
		"dry run that fails can't tell: find out why first. Otherwise delete what it lists " + deleteRestFor(url, id)
}

// ownWhereFirst is, for a run's own warning of upload id, stored under
// location, where to find a location the reservation doesn't record (""
// for one it does), and the upload's URL.
func ownWhereFirst(location, id string) (lead, url string) {
	if location == "" {
		lead = "this run's reservation records no location, so give the bucket and prefix of the destination this run " +
			"was given in place of BUCKET and PREFIX in each command here. "
		location = "s3://BUCKET/PREFIX"
	}
	return lead, location + "/uploads/" + id
}

// deleteRestFor is what the delete advice of upload id's reservation says
// after its dry run, of url, the upload's: the delete, the refusal of one
// that may still be storing, and the release once a dry run says nothing
// is stored, as delete says it. #2988 review, round 3: a warning in the dry
// run stops it, and the release takes a first dry run of that URL that
// listed objects of the upload. #3018 review, round 2: of a reservation
// whose run stored data, as far as it says, and left it
// (firstDryRunFindsNothing); deleteRestUnconfirmedFor is of one whose run
// S3 confirmed none of the writes of.
func deleteRestFor(url, id string) string {
	return deleteRestThen(url, id, firstDryRunFindsNothing(url))
}

// deleteRestUnconfirmedFor is deleteRestFor of a reservation S3 confirmed
// none of the writes of, which its run left (#3018): a first dry run at its
// recorded location that says nothing is stored, and a second 15 minutes
// after its run stopped, release it.
func deleteRestUnconfirmedFor(url, id string) string {
	return deleteRestThen(url, id, "If the first dry run already says that, its URL is the run's own, from the location "+
		"the reservation records, and S3 confirmed none of its chunks or files as stored, so the run left nothing stored "+
		"there, unless a write it sent whose answer was lost is still to land: run the dry run again 15 minutes after its "+
		"run stopped, and if it says that again, `cargoship budget release "+id+"` removes the reservation")
}

// deleteRestThen is deleteRestFor, saying nothing of a first dry run that
// finds nothing stored.
func deleteRestThen(url, id, nothing string) string {
	return "(`cargoship delete " + url + "`). If the dry run says `⛔ This delete would be REFUSED`, don't delete: it refuses one " +
		"written to in the last few minutes, as a run still storing it may be, so wait, and run the dry run again; any other " +
		"refusal says why. If it prints any line marked ⚠️ but its `Will delete` line, such as `⚠️ Not looked at:`, " +
		"`⚠️ Not listed:` or `⚠️ Kept:`, stop, and don't delete: something of the upload may be where it didn't look, or " +
		"stay stored or open after the delete, or there is something to check first, and the line says what. A `Kept:` " +
		"line it doesn't mark keeps what other uploads name, which their records count. Release the reservation " +
		"only once a dry run of that URL listed objects of the upload, and then, after the delete, a second dry run of that " +
		"same URL says `nothing else is stored under its uploads/" + id + "/; check the upload ID and the prefix`: then " +
		"`cargoship budget release " + id + "` removes the reservation. " + nothing
}

// firstDryRunFindsNothing is what the delete advice of a reservation whose
// run stored data, as far as it says, and left it, says of a first dry
// run, of url, that says nothing is stored: of a URL to fill in, that it
// is wrong; of one built from the location the reservation records, that
// it didn't look where the data is (#3018 review, round 2). Neither
// releases it.
func firstDryRunFindsNothing(url string) string {
	if strings.HasPrefix(url, "s3://BUCKET/PREFIX/") {
		return "If the first dry run already says nothing is stored, that URL is wrong, or the upload is stored elsewhere: " +
			"don't release; find where it is stored (`cargoship budget status` shows its location when the reservation " +
			"records one; otherwise the run's own warning or its log names it), and run the dry run there"
	}
	return "If the first dry run already says that, don't release: its run stored data, as far as the reservation says, " +
		"so it is stored where that dry run didn't look, or it was deleted another way, which a dry run can't tell apart; " +
		"find where it is stored (the run's own warning or its log names it), and run the dry run there"
}

func TestPrintGateReservations_SaysWhatAnIDsReleaseTakes(t *testing.T) {
	t.Run("one that can't be counted", func(t *testing.T) {
		r := statusAdviceBase()
		r.ID, r.UploadID, r.Unreadable = "r9", "up-9", "its load 0 in STANDARD: a negative size: -1 bytes"
		out := captureStdout(t, func() { printGateReservations([]cost.GateReservation{r}) })
		assert.Contains(t, out, "`cargoship budget release r9` removes it, and any other with its id that can't be counted "+
			"either, keeping each that can be; but if its run stored data, a record then counts none of that")
		assert.NotContains(t, out, "only it")
	})
	t.Run("one whose id another's is too", func(t *testing.T) {
		r := statusAdviceBase()
		r.ID, r.UploadID, r.Unreadable, r.SharedID = "r9", "up-9", "its id is another reservation's too", true
		r.Left, r.Expires = time.Time{}, r.Made.Add(cost.ReservationTTL)
		out := captureStdout(t, func() { printGateReservations([]cost.GateReservation{r}) })
		assert.Contains(t, out, "⚠️  upload up-9 can't be counted, so every gate refuses until 2027-01-04 10:00 UTC: its id is "+
			"another reservation's too. It was made at 2026-12-28 10:00 UTC by a run on host-a, which holds it, renewed until "+
			"2026-12-28 10:15 UTC. A run in flight that holds that id writes its own in place of every reservation with it at "+
			"its next renewal, within 5 minutes; if the gate still refuses then, `cargoship budget release r9` removes every "+
			"reservation with that id, not only this one. Either way, what the others' runs stored, if anything, is then "+
			"counted by no record, so once they are gone, for each of their uploads: "+cost.ReleasedWaysText("", "", "")+
			"\n") // #2993
		assert.NotContains(t, out, "keeping each that can be")
	})
}

// TestRunBudgetRelease_SaysWhichTwinItKeeps: a release by the own id of a
// reservation that can't be counted keeps another with that id that can be,
// as a running upload's may be, and says so.
func TestRunBudgetRelease_SaysWhichTwinItKeeps(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := filepath.Join(t.TempDir(), "budgets.json")
	usd := 10.0
	_, err := gateManager(t, store).UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: fixedWindow(-1, 30)})
	require.NoError(t, err)
	ctx := context.Background()
	load := budgetLoad{sizeGB: gibFor(0.90), objects: 1}
	running, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	defer func() { _ = running.Release() }()
	nameBudgetHold(io.Discard, running, "upload-a")
	stopped, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "b", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, stopped, "upload-b")
	ranBudgetHold(io.Discard, stopped, storedRun, "")
	endBudgetHold(io.Discard, stopped)
	require.ElementsMatch(t, []string{"upload-a", "upload-b"}, heldUploads(t, store))

	// The stopped run's, damaged, with the running one's id.
	file := filepath.Join(filepath.Dir(store), "budgets.reservations.json")
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	for _, e := range doc["reservations"].([]any) {
		if e := e.(map[string]any); e["upload_id"] == "upload-b" {
			e["id"] = running.ID()
			e["loads"].([]any)[0].([]any)[0].(map[string]any)["bytes"] = -1
		}
	}
	data, err = json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, data, 0o600))

	var out, warn bytes.Buffer
	require.NoError(t, runBudgetRelease(ctx, &out, &warn, store, running.ID()))
	assert.Contains(t, out.String(), "Released upload upload-b's reservation")
	assert.NotContains(t, out.String(), "upload-a")
	assert.Equal(t, "⚠️  Kept upload upload-a's reservation "+running.ID()+": it has the id of the one released, which "+
		"couldn't be counted, but it can be, so gates count it as before. `cargoship budget release "+running.ID()+"` again "+
		"removes it\n", warn.String())
	assert.Equal(t, []string{"upload-a"}, heldUploads(t, store), "the running upload's stays")
}
