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

// #3013: a completed upload's reservation, whose cost record failed, gave
// `budget reconcile --adopt --apply` as its way on, with no dry run first,
// against #2988's rule that every way that changes the ledger gives its
// check first: at the run's end, in `budget status`, and in a refusal that
// counts it. Each gives the dry run, what to check in it, then the
// --apply, then the release.

// completedSteps is the way on of upload id of project, completed under
// location, whose record failed: AdoptText's, spelled out.
func completedSteps(project, location, id string) string {
	return "`cargoship budget reconcile " + project + " --location " + location + " --adopt` is a dry run of its record, " +
		"which writes nothing: check that it reports upload " + id + " `adopted`, and nothing you don't expect, as --adopt " +
		"opens an entry for every upload under the location that no open entry stands for; then `cargoship budget reconcile " +
		project + " --location " + location + " --adopt --apply` records it, and then `cargoship budget release " + id +
		"` removes the reservation"
}

// leaveCompleted is a run of project a, gated by mgr, that completed
// upload-8 under s3://b/p, but whose record failed, so its reservation is
// left, marked completed: what the run's end says of it.
func leaveCompleted(t *testing.T, mgr *cost.Manager, load budgetLoad) string {
	t.Helper()
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, mgr, "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	require.NotNil(t, hold)
	nameBudgetHold(io.Discard, hold, "upload-8")
	ranBudgetHold(io.Discard, hold, storedRun, "")
	require.NoError(t, hold.Unrecorded("s3://b/p"))
	var warn bytes.Buffer
	endBudgetHold(&warn, hold)
	return warn.String()
}

// requireCompletedSteps checks that text gives upload-8's way on, the dry
// run first, and the --apply only once.
func requireCompletedSteps(t *testing.T, text string) {
	t.Helper()
	assert.Contains(t, text, completedSteps("a", "s3://b/p", "upload-8"))
	assert.Equal(t, 1, strings.Count(text, "--adopt --apply"), text)
	assert.Less(t, strings.Index(text, "--adopt`"), strings.Index(text, "--adopt --apply"), "the dry run first")
}

// requireCompletedAdvice checks each text that gives the way on of a
// completed upload's reservation on store, which leaveCompleted left:
// `budget status`, and the refusal of a gate, mgr's, that counts it.
func requireCompletedAdvice(t *testing.T, store string, mgr *cost.Manager, load budgetLoad) {
	t.Helper()
	stdout, stderr, err := runSplit(t, "budget", "status", "--global", "--store", store)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "⚠️  upload upload-8: completed on ")
	requireCompletedSteps(t, stdout)

	_, err = enforceBudgetCaps(context.Background(), io.Discard, mgr, "b", "STANDARD", "us-east-1", load)
	require.Error(t, err, "it counts against the ceiling")
	assert.Contains(t, err.Error(), "upload upload-8 was completed at ")
	requireCompletedSteps(t, err.Error())
}

func TestACompletedUploadsReservation_GivesTheDryRunFirst(t *testing.T) {
	store, load := sharedCeiling(t)
	warn := leaveCompleted(t, gateManager(t, store), load)
	assert.Contains(t, warn, "upload upload-8 is complete, but no record counts it")
	requireCompletedSteps(t, warn)
	requireCompletedAdvice(t, store, gateManager(t, store), load)
}

// #2993: a reservation that can't be counted gave, for once it is
// released, "resume its upload, or record what it stored (`budget
// reconcile … --adopt`, a dry run, and then with --apply)". But --adopt
// records only an upload that completed: it reports an interrupted one
// `no_final_manifest`. `budget status` says which delete's dry run tells,
// and the way for each.

// releasedWaysOf is ReleasedWaysText's for upload id of project p stored
// under location, spelled out.
func releasedWaysOf(id, location string) string {
	return "`cargoship delete " + location + "/uploads/" + id + " --dry-run` tells whether its upload completed, reading " +
		"it as a delete would, and deletes nothing. `Will delete upload: " + id + "` means it did: record it; `cargoship " +
		"budget reconcile p --location " + location + " --adopt` is a dry run of its record, which writes nothing: check " +
		"that it reports upload " + id + " `adopted`, and nothing you don't expect, as --adopt opens an entry for every " +
		"upload under the location that no open entry stands for; then `cargoship budget reconcile p --location " +
		location + " --adopt --apply` records it. `Will delete interrupted upload: " + id + "` or `Will delete upload with " +
		"no manifest: " + id + "` means it didn't, and `budget reconcile --adopt` can't record it (it reports it " +
		"`no_final_manifest`): resuming it where its run ran (`cargoship resume " + id + "`) counts what it stored, or, if " +
		"it won't be resumed, delete it, after the checks `cargoship budget release --help` gives. A dry run that fails " +
		"can't tell: find out why first, with the uploader's key or credentials"
}

func TestPrintGateReservations_AReleasedOnesWaysOnAreForHowItsUploadEnded(t *testing.T) {
	t.Run("one that can't be counted", func(t *testing.T) {
		r := statusAdviceBase()
		r.ID, r.UploadID, r.Unreadable = "r9", "up-9", "its load 0 in STANDARD: a negative size: -1 bytes"
		out := captureStdout(t, func() { printGateReservations([]cost.GateReservation{r}) })
		assert.Contains(t, out, "`cargoship budget release r9` removes it, and any other with its id that can't be counted "+
			"either, keeping each that can be; but if its run stored data, a record then counts none of that once it is "+
			"released: "+releasedWaysOf("up-9", "s3://b/p")+"\n")
		assert.NotContains(t, out, "resume its upload, or record what it stored")
	})
	t.Run("one whose id another's is too", func(t *testing.T) {
		r := statusAdviceBase()
		r.ID, r.UploadID, r.Unreadable, r.SharedID = "r9", "up-9", "its id is another reservation's too", true
		r.Left, r.Expires = time.Time{}, r.Made.Add(cost.ReservationTTL)
		out := captureStdout(t, func() { printGateReservations([]cost.GateReservation{r}) })
		assert.Contains(t, out, "Either way, what the others' runs stored, if anything, is then counted by no record, so "+
			"once they are gone, for each of their uploads: `cargoship delete s3://BUCKET/PREFIX/uploads/ID --dry-run`, of "+
			"the upload its run's own warning or its log names, tells whether its upload completed")
		assert.Contains(t, out, "`cargoship budget reconcile PROJECT --location s3://BUCKET/PREFIX --adopt` is a dry run")
		assert.NotContains(t, out, "resume their uploads, or record what they stored")
	})
}

func TestBudgetReleaseHelp_SaysAReleasedInterruptedUploadIsNoReconcilesToRecord(t *testing.T) {
	stdout, _, err := runSplit(t, "budget", "release", "--help")
	require.NoError(t, err)
	help := strings.Join(strings.Fields(stdout), " ")
	assert.Contains(t, help, "A release while the data is still stored leaves it counted by no record: until its upload "+
		"is resumed, for one that didn't complete, which budget reconcile --adopt can't record (it reports it "+
		"no_final_manifest); or until budget reconcile --adopt records it, after its dry run, for one that did.")
	assert.NotContains(t, help, "until its upload is resumed or budget reconcile --adopt records it")
}

// #3027 item 4: `budget release ''` exited 1, though an empty id is a
// usage error, as #2891 made other empty values; and `budget release
// --unreadable` on a store with no reservations at all said "each can be
// counted".

func TestBudgetRelease_AnEmptyIDIsAUsageError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := filepath.Join(t.TempDir(), "budgets.json")
	_, stderr, err := runSplit(t, "budget", "release", "", "--store", store)
	require.ErrorIs(t, err, ErrUsage, stderr)
	assert.Equal(t, 2, ExitCode(err))
	assert.ErrorContains(t, err, "an empty id names no reservation: give the upload's id, or the reservation's, or --unreadable")
}

func TestBudgetReleaseUnreadable_SaysWhetherThereAreAny(t *testing.T) {
	store, load := sharedCeiling(t)
	_, _, err := runSplit(t, "budget", "release", "--unreadable", "--store", store)
	assert.EqualError(t, err, "no budget reservation is unreadable: the store holds none")

	hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hold.Release() })
	_, _, err = runSplit(t, "budget", "release", "--unreadable", "--store", store)
	assert.EqualError(t, err, "no budget reservation is unreadable: each of the 1 the store holds can be counted")
}

// #3059 review: two reservations with one id can each be read, and their
// loads counted, so --unreadable releases neither; but every gate refuses
// for the id they share, and the command said "each of the 2 the store
// holds can be counted". It names the id, the uploads whose reservations
// hold it, and the release by that id that removes them, after the checks
// `budget status` gives for one whose id another has.

// shareOneID gates three uploads of project a on mgr's managers: upload-a,
// still running, and upload-b and upload-c, whose runs stopped after they
// stored data. With edit, which rewrites the store's reservations document,
// it gives upload-b's reservation upload-a's id, and returns that id: each
// can be counted, but every gate refuses for the id they share. And it
// damages upload-c's load, so that one can't be counted itself: --unreadable
// releases it. The holds are all made first, as the gate refuses after.
func shareOneID(t *testing.T, mgr func() *cost.Manager, edit func(func(doc map[string]any))) string {
	t.Helper()
	ctx := context.Background()
	load := budgetLoad{sizeGB: gibFor(0.10), objects: 1}
	running, err := enforceBudgetCaps(ctx, io.Discard, mgr(), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	require.NotNil(t, running)
	t.Cleanup(func() { _ = running.Release() })
	nameBudgetHold(io.Discard, running, "upload-a")
	for _, id := range []string{"upload-b", "upload-c"} {
		stopped, err := enforceBudgetCaps(ctx, io.Discard, mgr(), "a", "STANDARD", "us-east-1", load)
		require.NoError(t, err)
		require.NotNil(t, stopped)
		nameBudgetHold(io.Discard, stopped, id)
		ranBudgetHold(io.Discard, stopped, storedRun, "")
		endBudgetHold(io.Discard, stopped) // left: its run stored data no record counts
	}
	edit(func(doc map[string]any) {
		for _, e := range doc["reservations"].([]any) {
			switch e := e.(map[string]any); e["upload_id"] {
			case "upload-b":
				e["id"] = running.ID()
			case "upload-c":
				e["loads"].([]any)[0].([]any)[0].(map[string]any)["bytes"] = -1
			}
		}
	})
	return running.ID()
}

// requireReleasedTheDamagedOne runs `budget release --unreadable` on store,
// which holds upload-c's damaged reservation beside the two that share id
// (shareOneID):
// it releases upload-c's, and says, on stderr, that the two can't be
// counted all the same.
func requireReleasedTheDamagedOne(t *testing.T, store, id string) {
	t.Helper()
	stdout, stderr, err := runSplit(t, "budget", "release", "--unreadable", "--store", store)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "✅ Released upload upload-c's reservation")
	assert.Contains(t, stderr, "⚠️  Still, 1 of the 2 the store holds can't be counted, so every gate refuses while it is: id "+
		id+", which upload-a's and upload-b's reservations share. A run in flight that holds that id writes its own")
	assert.Contains(t, stderr, "`"+cost.ReleaseCommand(id)+"` removes every reservation with that id, not only one.")
}

// requireNamesTheSharedID checks that err, `budget release --unreadable`'s
// on a store whose two reservations share id, says they can't be counted,
// and gives the release by id after the checks, not that each can be.
func requireNamesTheSharedID(t *testing.T, err error, id string) {
	t.Helper()
	require.Error(t, err)
	assert.Equal(t, ExitError, ExitCode(err))
	msg := err.Error()
	assert.NotContains(t, msg, "can be counted", "every gate refuses for them")
	assert.Contains(t, msg, "no budget reservation is unreadable, so --unreadable releases none, but 1 of the 2 the store "+
		"holds can't be counted, so every gate refuses while it is: id "+id+", which upload-a's and upload-b's reservations share")
	assert.Contains(t, msg, "A run in flight that holds that id writes its own in place of every reservation with it at its "+
		"next renewal, within 5 minutes; if the gate still refuses then, `"+cost.ReleaseCommand(id)+"` removes every "+
		"reservation with that id, not only one. Either way, what the others' runs stored, if anything, is then counted by "+
		"no record, so once they are gone, for each of their uploads: "+cost.ReleasedWaysText("", "", ""))
}

func TestBudgetReleaseUnreadable_NamesTheIDTwoReservationsShare(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := filepath.Join(t.TempDir(), "budgets.json")
	usd := 10.0
	_, err := gateManager(t, store).UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: fixedWindow(-1, 30)})
	require.NoError(t, err)
	file := filepath.Join(filepath.Dir(store), "budgets.reservations.json")
	edit := func(f func(map[string]any)) {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		var doc map[string]any
		require.NoError(t, json.Unmarshal(data, &doc))
		f(doc)
		data, err = json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(file, data, 0o600))
	}
	id := shareOneID(t, func() *cost.Manager { return gateManager(t, store) }, edit)

	// With one it releases, it says so of the two all the same.
	requireReleasedTheDamagedOne(t, store, id)
	assert.ElementsMatch(t, []string{"upload-a", "upload-b"}, heldUploads(t, store), "it released upload-c's only")
	// With none, it says why the gate refuses.
	_, _, err = runSplit(t, "budget", "release", "--unreadable", "--store", store)
	requireNamesTheSharedID(t, err, id)
	assert.ElementsMatch(t, []string{"upload-a", "upload-b"}, heldUploads(t, store), "it released neither")
}
