package cmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #2988: `budget status` and a run's own warning gave a ready-made
// `cargoship delete` of the upload a left reservation names, with no dry
// run first, and status's line for a reservation that can't be counted gave
// its release with no word of what that costs.

// statusAdviceBase is a reservation a run on host-a left, of upload up-1
// stored under s3://b/p, for each test to vary.
func statusAdviceBase() cost.GateReservation {
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	return cost.GateReservation{UploadID: "up-1", ID: "r1", Project: "p", Host: "host-a", Made: at, Left: at.Add(time.Hour),
		Expires: at.Add(cost.LeftReservationTTL), Keep: at.Add(cost.LeftReservationTTL), Location: "s3://b/p"}
}

func TestPrintGateReservations_ChecksBeforeEachDelete(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(*cost.GateReservation)
		lead string
	}{
		{"refused", func(r *cost.GateReservation) { r.Refused, r.NoResume = true, true },
			"A check refused its version, so no resume may complete it. "},
		{"state removed", func(r *cost.GateReservation) { r.StateRemoved, r.NoResume = true, true },
			"Its cleanup removed its resume state, so no resume can finish it. "},
		{"no resume", func(r *cost.GateReservation) { r.NoResume = true }, "Its source is gone, so it can't be resumed. "},
		{"resumable", func(*cost.GateReservation) {}, "Resuming it records it (`cargoship resume up-1`). "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := statusAdviceBase()
			tc.mod(&r)
			out := captureStdout(t, func() { printGateReservations([]cost.GateReservation{r}) })
			assert.Contains(t, out, tc.lead+"To delete what it stored, first check that it is your stopped run's: that run's "+
				"own warning named the upload, or `cargoship budget status` shows that run's host and when it stopped. Then "+
				"`cargoship delete s3://b/p/uploads/up-1 --dry-run` reads it as the delete would, and deletes nothing. If it says "+
				"`Will delete upload: up-1`, it read the upload's final manifest, so the upload completed: don't delete it")
			assert.Contains(t, out, cost.DeleteWaysText(r, true)+"\n", "status says what a refusal does")
			first := strings.Index(out, "cargoship delete")
			assert.True(t, strings.HasPrefix(out[first:], "cargoship delete s3://b/p/uploads/up-1 --dry-run`"), out)
		})
	}
	t.Run("a failed cycle", func(t *testing.T) {
		r := statusAdviceBase()
		r.Series, r.Location = true, ""
		out := captureStdout(t, func() { printGateReservations([]cost.GateReservation{r}) })
		assert.Contains(t, out, "until 2027-01-04 10:00 UTC at the earliest. While the writer holds the cycle's resume state "+
			"(`cargoship fleet status` counts those under HELD, and `cargoship resume list` on the writer names them), "+
			"`cargoship resume up-1` there, with the agent stopped, finishes the cycle")
		assert.Contains(t, out, "names the upload among the writer's `unfinished_uploads`: check that it is there. Its "+
			"reservation records no location, so first find where the upload is stored: the destination its run was given, as "+
			"that run's command or its log names it. Give its bucket and prefix in place of BUCKET and PREFIX in each command "+
			"here. Then, with credentials that can delete, which the writer's can't, `cargoship delete "+
			"s3://BUCKET/PREFIX/uploads/up-1 --dry-run`") // #3067: where to find its location first
		assert.Contains(t, out, cost.CycleWaysText(r, true)+"\n")
	})
}

func TestPrintGateReservations_OneThatCantBeCountedSaysWhatItsReleaseCosts(t *testing.T) {
	r := statusAdviceBase()
	r.ID, r.UploadID, r.Unreadable = "r9", "up-9", "its load 0 in STANDARD: a negative size: -1 bytes"
	out := captureStdout(t, func() { printGateReservations([]cost.GateReservation{r}) })
	assert.Contains(t, out, "⚠️  upload up-9 can't be counted, so every gate refuses until 2027-01-04 10:00 UTC: its load 0 in "+
		"STANDARD: a negative size: -1 bytes. It was made at 2026-12-28 10:00 UTC by a run on host-a, which left it at "+
		"2026-12-28 11:00 UTC, holding data it stored. `cargoship budget release r9` removes it, and any other with its id "+
		"that can't be counted either, keeping each that can be; but if its run "+
		"stored data, a record then counts none of that once it is released: "+cost.ReleasedWaysText("p", "s3://b/p", "up-9")+
		"\n") // #2993

	r.Left, r.Host, r.ID, r.UploadID = time.Time{}, "", "", ""
	out = captureStdout(t, func() { printGateReservations([]cost.GateReservation{r}) })
	assert.Contains(t, out, "⚠️  a reservation with no id can't be counted, so every gate refuses until 2027-01-04 10:00 UTC: its "+
		"load 0 in STANDARD: a negative size: -1 bytes. It was made at 2026-12-28 10:00 UTC by a run. `cargoship budget "+
		"release --unreadable` removes it, and every other that can't be counted;")
}

func TestEndBudgetHold_GivesEachDeleteItsDryRunFirst(t *testing.T) {
	steps := func(location string) string { return ownDeleteWaysFor(location, "upload-9") } // #3067
	for name, tc := range map[string]struct {
		mark   func(h *cost.BudgetHold)
		series bool
		says   string
	}{
		"a refused run": {mark: func(h *cost.BudgetHold) { h.Refused("s3://b/p") },
			says: "A check refused its version, so no resume may complete it. " + steps("s3://b/p") +
				"; running the command that started the upload again stores a new version\n"},
		"a run whose cleanup removed its resume state": {mark: func(h *cost.BudgetHold) { h.ResumeStateRemoved("s3://b/p") },
			says: "Its failure's cleanup removed its resume state, so no resume can finish it. " +
				steps("s3://b/p") + ". Running the same command again stores it afresh\n"},
		"a run with no source": {mark: func(h *cost.BudgetHold) { h.Unresumable("s3://b/p") },
			says: "It can't be resumed, since its source is gone. " + steps("s3://b/p") +
				"; running the same command again stores it afresh\n"},
		"a resumable run": {says: "Resuming the upload records it, which settles the reservation (`cargoship resume upload-9`). " +
			resumableOwnDeleteWaysFor("", "upload-9") + "\n"},
		"a failed cycle": {series: true, says: "so its later cycles of the watch path keep the reservation counted. While the " +
			"writer holds the cycle's resume state (`cargoship fleet status` counts those under HELD, and `cargoship resume " +
			"list` on the writer names them), `cargoship resume upload-9` there, with the agent stopped, finishes the cycle"},
		"a refused cycle": {series: true, mark: func(h *cost.BudgetHold) { h.Refused("s3://b/w") },
			says: "No resume can finish it, since a check refused its version, or its resume state is gone, and the writer's " +
				"credentials can't delete, so use credentials that can. " + steps("s3://b/w") + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			store, load := sharedCeiling(t)
			if tc.series {
				load.series = "ghostship:w1"
			}
			hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			nameBudgetHold(io.Discard, hold, "upload-9")
			ranBudgetHold(io.Discard, hold, storedRun, "")
			if tc.mark != nil {
				tc.mark(hold)
			}
			var warn bytes.Buffer
			endBudgetHold(&warn, hold)
			assert.Contains(t, warn.String(), tc.says)
			assert.NotContains(t, warn.String(), "your stopped run's", "the run's own warning names its own upload")
		})
	}
}

// TestPrintGateReservations_ADatedPastOneGivesOneSetOfSteps is the #3058
// review's, round 5: `budget status` printed DatedBeyondText's record of a
// left or stopped reservation dated past what a gate writes, whose upload
// completed, its dry run first and the release by its own id, and then the
// line of how its run ended, whose record differs (--apply with no dry
// run, and the release by the upload's id). It prints one set of steps,
// the dry run first; and one for a reservation whose run named no upload.
func TestPrintGateReservations_ADatedPastOneGivesOneSetOfSteps(t *testing.T) {
	far := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, mod := range map[string]func(*cost.GateReservation){
		"left, completed": func(r *cost.GateReservation) { r.Completed = r.Made },
		"stopped, completed": func(r *cost.GateReservation) {
			r.Completed, r.Left, r.Stopped, r.Expires = r.Made, time.Time{}, true, r.Made.Add(time.Minute)
		},
		"left, unnamed": func(r *cost.GateReservation) { r.UploadID = "" },
		"stopped, unnamed": func(r *cost.GateReservation) {
			r.UploadID, r.Left, r.Stopped, r.Expires = "", time.Time{}, true, r.Made.Add(time.Minute)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := statusAdviceBase()
			r.Expires, r.Keep, r.DatedBeyond = far, far, r.Made.Add(cost.LeftReservationTTL+cost.ReservationTTL)
			mod(&r)
			out := captureStdout(t, func() { printGateReservations([]cost.GateReservation{r}) })
			if r.UploadID == "" {
				assert.Equal(t, 1, strings.Count(out, cost.ReleaseCommand(r.ID)), "one release:\n%s", out)
				return
			}
			assert.Equal(t, 2, strings.Count(out, "budget reconcile"), "one record, its dry run and its --apply:\n%s", out)
			assert.Less(t, strings.Index(out, "--adopt` is a dry run of its record"), strings.Index(out, "--adopt --apply`"))
			assert.NotContains(t, out, "`"+cost.ReleaseCommand(r.UploadID)+"`", "its own id's release, the one it gives")
		})
	}
}
