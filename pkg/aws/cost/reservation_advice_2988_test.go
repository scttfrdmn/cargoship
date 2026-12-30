package cost

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// #2988: the ways on a refusal and `budget status` give for a reservation
// read from the shared budget store, which any machine using it can write,
// fleet writers included, printed a ready-made `cargoship delete` of the
// upload it names, and delete removes a completed upload as readily as a
// stopped one. A reservation that couldn't be counted was called a corrupt
// accrual ledger, which troubleshooting says to move aside, losing its
// records; and one bad reservation was told to delete the whole file.

// adviceBase is a reservation a run on host-a left, of upload up-1 stored
// under s3://b/p, for each test to vary.
func adviceBase() GateReservation {
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	return GateReservation{UploadID: "up-1", ID: "r1", Project: "p", Host: "host-a", Made: at, Left: at.Add(time.Hour),
		Expires: at.Add(LeftReservationTTL), Location: "s3://b/p"}
}

// sharedDeleteWays is what a refusal, and `budget status`, say before and
// around a delete of what adviceBase's upload stored.
const sharedDeleteWays = "To delete what it stored, first check that it is your stopped run's: that run's own warning named the " +
	"upload, or `cargoship budget status` shows that run's host and when it stopped. Then `cargoship delete " +
	"s3://b/p/uploads/up-1 --dry-run` reads it as the delete would, and deletes nothing. If it says `Will delete upload: up-1`, " +
	"it read the upload's final manifest, so the upload completed: don't delete it; ask whoever stored it, or record it: " +
	"`cargoship budget reconcile p --location s3://b/p --adopt` is a dry run of its record, which writes nothing: check that " +
	"it reports upload up-1 `adopted`, and nothing you don't expect, as --adopt opens an entry for every upload under the " +
	"location that no open entry stands for; then `cargoship budget reconcile p --location s3://b/p --adopt --apply` records " +
	"it, and then `cargoship budget release up-1` removes the reservation. Only `Will delete interrupted upload: up-1` or `Will delete upload with no " +
	"manifest: up-1` is of one that didn't complete, and a dry run that fails can't tell (an encrypted manifest read without " +
	"its key, a denied read, a network failure): stop, and find out why with the uploader's key or credentials. For one that " +
	"didn't complete, delete what it lists (`cargoship delete s3://b/p/uploads/up-1`). If the dry run says `⛔ This delete " +
	"would be REFUSED`, don't delete: it refuses one written to in the last few minutes, as a run still storing it may be, so " +
	"wait, and run the dry run again; any other refusal says why. " + releasedOnceNothingIsStored

// assertInOrder asserts that each of parts is in text, after the one before.
func assertInOrder(t *testing.T, text string, parts ...string) {
	t.Helper()
	at := 0
	for _, p := range parts {
		i := strings.Index(text[at:], p)
		if !assert.GreaterOrEqual(t, i, 0, "%q after %q in\n%s", p, text[:at], text) {
			return
		}
		at += i + len(p)
	}
}

func TestLeftReservationText_ChecksBeforeItsDelete(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(*GateReservation)
		lead string
	}{
		{"refused", func(r *GateReservation) { r.Refused, r.NoResume = true, true }, "so no resume may complete it. "},
		{"state removed", func(r *GateReservation) { r.StateRemoved, r.NoResume = true, true }, "so no resume can finish it. "},
		{"no resume", func(r *GateReservation) { r.NoResume = true }, "so it can't be resumed. "},
		{"resumable", func(*GateReservation) {}, "records it and replaces the reservation. "},
	} {
		for _, stopped := range []bool{false, true} {
			r := adviceBase()
			tc.mod(&r)
			name := tc.name
			if stopped {
				r.Left, r.Stopped, r.Keep = time.Time{}, true, r.Expires
				name += ", stopped"
			}
			ways := sharedDeleteWays
			if stopped { // its run may still be storing
				ways = strings.Replace(ways, "To delete what it stored, first", "To delete what it stored, once that run is gone, first", 1)
			}
			t.Run(name, func(t *testing.T) {
				text := leftReservationText(r)
				assert.Contains(t, text, tc.lead+ways)
				// No delete before its checks, and its dry run's.
				first := strings.Index(text, "cargoship delete")
				assert.Greater(t, first, strings.Index(text, "your stopped run's"), text)
				assert.True(t, strings.HasPrefix(text[first:], "cargoship delete s3://b/p/uploads/up-1 --dry-run`"), text)
				assertInOrder(t, text, "`cargoship delete s3://b/p/uploads/up-1 --dry-run`", "`Will delete upload: up-1`",
					"(`cargoship delete s3://b/p/uploads/up-1`)", "`⛔ This delete would be REFUSED`",
					"`nothing else is stored under its uploads/up-1/;", "`cargoship budget release up-1`")
			})
		}
	}
}

func TestLeftReservationText_AFailedCyclesWaysOn(t *testing.T) {
	t.Run("one its writer may still resume", func(t *testing.T) {
		for _, stopped := range []bool{false, true} {
			r := adviceBase()
			r.Series, r.Location = true, ""
			if stopped {
				r.Left, r.Stopped, r.Keep = time.Time{}, true, r.Expires
			}
			text := leftReservationText(r)
			assert.Contains(t, text, "While the writer holds the cycle's resume state (`cargoship fleet status` counts those under "+
				"HELD, and `cargoship resume list` on the writer names them), `cargoship resume up-1` there, with the agent "+
				"stopped, finishes the cycle, records it, but doesn't replace the reservation, which records no location, so "+
				"both are counted until this one is released: once that resume has completed, and `cargoship budget status` "+
				"shows this as the upload's only reservation, `cargoship budget release up-1` removes it. Once the agent "+ // #3018 review, round 5
				"retires the state, as it "+
				"does when a later cycle of the watch path completes or more than a few have failed in a row, `cargoship fleet "+
				"status --json` names the upload among the writer's `unfinished_uploads`: check that it is there. Its reservation "+
				"records no location, so first find where the upload is stored: the destination its run was given, as that "+
				"run's command or its log names it. Give its bucket and prefix in place of BUCKET and PREFIX in each command "+
				"here. Then, with "+
				"credentials that can delete, which the writer's can't, `cargoship delete s3://BUCKET/PREFIX/uploads/up-1 "+
				"--dry-run` lists what S3 holds of it; delete that (`cargoship delete s3://BUCKET/PREFIX/uploads/up-1`). If the dry "+
				"run says `⛔ This delete would be REFUSED`, don't delete: it refuses one written to in the last few minutes, as a "+
				"run still storing it may be, so wait, and run the dry run again; any other refusal says why. "+
				releasedOnceNothingIsStored)
			assert.Less(t, strings.Index(text, "unfinished_uploads"), strings.Index(text, "cargoship delete"), "its check first")
		}
	})
	t.Run("one no resume can finish", func(t *testing.T) {
		for name, mod := range map[string]func(*GateReservation){
			"refused":       func(r *GateReservation) { r.Refused, r.NoResume = true, true },
			"state removed": func(r *GateReservation) { r.StateRemoved, r.NoResume = true, true },
		} {
			t.Run(name, func(t *testing.T) {
				r := adviceBase()
				r.Series = true
				mod(&r)
				text := leftReservationText(r)
				assert.Contains(t, text, "No resume can finish it, since a check refused its version, or its resume state is "+
					"gone, and the writer's credentials can't delete, so use credentials that can. "+sharedDeleteWays)
				assert.NotContains(t, text, "cargoship resume")
			})
		}
	})
}

// TestReserveUploads_AResumeOfAFailedCycleReplacesItsReservation: a
// `cargoship resume` of a failed cycle's upload, which names the upload and
// no series (resumeGateLoad), replaces the reservation the cycle left, so
// the cycle's ways on can give the resume: it counts the cycle's data once,
// as its own.
func TestReserveUploads_AResumeOfAFailedCycleReplacesItsReservation(t *testing.T) {
	store := reservedLifetimeBudget(t, 15)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	holds, err := ms[0].ReserveUploads("p", HoldRequest{Series: "ghostship:writer-1", Loads: [][]NewUpload{bigLoad}})
	require.NoError(t, err)
	storing(t, holds[0], "cycle-0")
	left, err := holds[0].End()
	require.NoError(t, err)
	require.True(t, left, "the failed cycle's data is still in S3")
	cycle := holds[0].ID()

	resumed, err := ms[1].ReserveUploads("p", HoldRequest{UploadID: "cycle-0", Loads: [][]NewUpload{bigLoad}})
	require.NoError(t, err)
	defer func() { require.NoError(t, resumed[0].Release()) }()
	assert.Equal(t, []string{resumed[0].ID()}, reservationsIn(t, store), "the resume's replaced the cycle's %s", cycle)
}

func TestJudgeReservations_OneThatCantBeCountedIsNoCorruptLedger(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	dead, err := ms[0].ReserveWindowBudgets("p", "up-9", bigLoad)
	require.NoError(t, err)
	dead.abandon()
	editReservations(t, store, func(e map[string]any) { firstLoad(e)["bytes"] = -1 })

	_, err = ms[1].ReserveWindowBudgets("p", "", smallLoad)
	var ue *BudgetUnenforceableError
	require.ErrorAs(t, err, &ue)
	assert.ErrorIs(t, err, ErrBudgetStoreCorrupt, "it refuses as one that can't be read does")
	text := err.Error()
	assert.True(t, strings.HasPrefix(text, "the cost budget can't be enforced: one of the budget gate's reservations can't be "+
		"counted, but the accrual ledger itself is fine: budget gate reservations "), text)
	assert.NotContains(t, text, "accrual ledger is corrupt")
	assert.NotContains(t, text, "can be deleted", "one bad entry is no reason to delete the file")
	assert.Contains(t, text, "upload up-9's reservation can't be counted: its load 0 in STANDARD: a negative size: -1 bytes")
	assert.Contains(t, text, "`cargoship budget release "+dead.res.ID+"` removes it, and any other with its id that can't be "+
		"counted either, keeping each that can be; but if its run stored data, a "+
		"record then counts none of that, so check `cargoship budget status` first, which shows the run that made it, and "+
		"whether that run left it holding data it stored: once it is released: "+ReleasedWaysText("p", "", "up-9")) // #2993
}

// TestJudgeReservations_ALedgerThatCantBeUsedIsSaidFirst: a refusal for a
// reservation that can't be counted says the accrual ledger is fine, so
// it checks the ledger first, as one for reservations that can't be read
// does: a corrupt ledger is said as such.
func TestJudgeReservations_ALedgerThatCantBeUsedIsSaidFirst(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{})}
	dead, err := ms[0].ReserveWindowBudgets("p", "up-9", bigLoad)
	require.NoError(t, err)
	dead.abandon()
	editReservations(t, store, func(e map[string]any) { firstLoad(e)["bytes"] = -1 })
	path, err := store.file()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(accrualSibling(path), []byte(`{"format": 1, "entries": [`), 0o600))

	_, err = testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
	var ue *BudgetUnenforceableError
	require.ErrorAs(t, err, &ue)
	assert.Contains(t, err.Error(), "the accrual ledger is corrupt: ")
	assert.NotContains(t, err.Error(), "the accrual ledger itself is fine")
}

func TestReserveWindowBudgets_ReservationsThatCantBeReadAreNoCorruptLedger(t *testing.T) {
	for name, tc := range map[string]struct {
		doc       string
		says, not []string
	}{
		"unparseable": {doc: "{not json", says: []string{
			"the cost budget can't be enforced: the budget gate's reservations can't be used, but the accrual ledger itself " +
				"is fine: budget gate reservations ",
			"(cargoship will not overwrite it. It holds only the budget gate's reservations, none of the accrual ledger's " +
				"records: those of uploads in flight, and of those whose runs stopped before a record counted what they stored. " +
				"Once no budget-checked upload is running against the store, it can be deleted, and the next gate starts it " +
				"afresh; but what each of those stopped runs stored is then counted by no record, until its upload is resumed, " +
				"or, for one that completed, `cargoship budget reconcile PROJECT --location s3://BUCKET/PREFIX --adopt` is a " +
				"dry run of its record, which writes nothing: check that it reports the upload `adopted`, and nothing you don't " +
				"expect, and then the same command with --apply records it (it can't record one that didn't complete, which it " +
				"reports `no_final_manifest`: `cargoship budget release --help` says how to tell which). So copy it aside " +
				"first: it names those uploads)"}, // #2993; #3067: what to check in the dry run, before its --apply
			not: []string{"accrual ledger is corrupt", "budget store is unreadable"}},
		"a newer format": {doc: `{"format": 2}`, says: []string{
			"the cost budget can't be enforced: the budget gate's reservations can't be used, but the accrual ledger itself " +
				"is fine: budget gate reservations ",
			": a newer cargoship wrote them: format 2, and this cargoship reads format 1; upgrade cargoship to read them"},
			not: []string{"wrote the accrual ledger", "can be deleted"}},
	} {
		t.Run(name, func(t *testing.T) {
			store := reservedLifetimeBudget(t, 10)
			path, err := store.file()
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(reservationSibling(path), []byte(tc.doc), 0o600))
			_, err = testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", bigLoad)
			var ue *BudgetUnenforceableError
			require.True(t, errors.As(err, &ue), "%v", err)
			for _, s := range tc.says {
				assert.Contains(t, err.Error(), s)
			}
			for _, s := range tc.not {
				assert.NotContains(t, err.Error(), s)
			}
		})
	}
}

func TestReservationCommands_AreQuotedAndTerminalSafe(t *testing.T) {
	r := adviceBase()
	r.UploadID, r.Location, r.Refused, r.NoResume = "-up 1;\x1b[2J", "s3://b/my data", true, true
	text := leftReservationText(r)
	assert.NotContains(t, text, "\x1b", "nothing from the shared store reaches the terminal raw")
	safe := func(s string) string { return termsafe.Line(shellarg.Quote(s)) }
	for _, cmd := range []string{"`Will delete upload: " + termsafe.Line("-up 1;\x1b[2J") + "`",
		"`nothing else is stored under its uploads/" + termsafe.Line("-up 1;\x1b[2J") + "/;",
		"`cargoship delete " + safe("s3://b/my data/uploads/-up 1;\x1b[2J") + " --dry-run`",
		"`cargoship budget reconcile p --location " + safe("s3://b/my data") + " --adopt`",
		"`cargoship budget release -- " + safe("-up 1;\x1b[2J") + "`"} {
		assert.Contains(t, text, cmd)
	}
}
