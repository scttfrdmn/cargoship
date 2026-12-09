package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #2036: `budget entry close` and `budget entry reattribute`.

// entryRun runs o on the default budget store, and returns its output and
// its stderr.
func entryRun(t *testing.T, o entryOptions) (string, string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	o.stderr = &stderr
	err := runBudgetEntry(context.Background(), &out, "", o)
	return out.String(), stderr.String(), err
}

// entryStore is a local budget store of t's own holding one upload of
// project "p", "up-x": a GiB of GLACIER_IR in two objects under s3://b/p,
// its entry recorded recorded (moved back from now, as a store hand-edited
// to an earlier upload). It returns the store's accrual ledger file.
func entryStore(t *testing.T, recorded time.Time) string {
	t.Helper()
	sibling := reconcileStore(t)
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "up-x",
		[]cost.ClassUsage{{StorageClass: cargoconfig.StorageClassGlacierIR, SizeBytes: 1 << 30, StoredBytes: 1 << 30, Objects: 2, Location: "s3://b/p"}},
		"us-east-1", "up-x", "p", nil))
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(fileBytes(t, sibling), &doc))
	var entries []map[string]any
	require.NoError(t, json.Unmarshal(doc["entries"], &entries))
	require.Len(t, entries, 1)
	entries[0]["start"], entries[0]["accrue_from"] = recorded.UTC().Format(time.RFC3339Nano), recorded.UTC().Format(time.RFC3339Nano)
	raw, err := json.Marshal(entries)
	require.NoError(t, err)
	doc["entries"] = raw
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sibling, data, 0o600))
	require.Len(t, accrualEntryOf(t, "up-x"), 1, "the store reads back")
	return sibling
}

// entryOf is a change of "up-x" by hand of op at at.
func entryOf(op cost.HandOp, at time.Time) entryOptions {
	o := entryOptions{op: op, project: "p", upload: "up-x", location: "s3://b/p", class: "GLACIER_IR",
		at: at.UTC().Format(time.RFC3339), note: "counted by hand"}
	if op == cost.HandReattribute {
		o.to = "q"
	}
	return o
}

// TestBudgetEntry_Refusals: a change by hand that can't be made exits 2,
// says why and that nothing was changed, and leaves the store's ledger as
// it was, byte for byte.
func TestBudgetEntry_Refusals(t *testing.T) {
	now := time.Now().UTC()
	for name, tc := range map[string]struct {
		op  cost.HandOp
		f   func(*entryOptions)
		why string
	}{
		"a malformed --at":           {cost.HandClose, func(o *entryOptions) { o.at = "31 Jan" }, `--at "31 Jan" isn't an RFC 3339 time`},
		"no --at":                    {cost.HandClose, func(o *entryOptions) { o.at = "" }, "--at gives no time"},
		"an --at after now":          {cost.HandClose, func(o *entryOptions) { o.at = now.Add(time.Hour).Format(time.RFC3339) }, "is after now"},
		"an --at before its start":   {cost.HandClose, func(o *entryOptions) { o.at = now.AddDate(0, 0, -4).Format(time.RFC3339) }, "is before entry"},
		"no note":                    {cost.HandClose, func(o *entryOptions) { o.note = "" }, "--note: its note is empty"},
		"no entry matches":           {cost.HandClose, func(o *entryOptions) { o.class = "STANDARD" }, `no entry of project "p" matches`},
		"--location and none":        {cost.HandClose, func(o *entryOptions) { o.noLocation = true }, "--no-location and --location"},
		"another project's":          {cost.HandClose, func(o *entryOptions) { o.project = "z" }, `no entry of project "z" matches`},
		"no --to":                    {cost.HandReattribute, func(o *entryOptions) { o.to = "" }, "--to names no project"},
		"--to the entry's own":       {cost.HandReattribute, func(o *entryOptions) { o.to = "p" }, `--to "p" is the entry's own project`},
		"an --entry it doesn't hold": {cost.HandReattribute, func(o *entryOptions) { o.entry = "nope" }, `project "p" has no entry "nope"`},
	} {
		t.Run(name, func(t *testing.T) {
			sibling := entryStore(t, now.AddDate(0, 0, -3))
			before := fileBytes(t, sibling)
			o := entryOf(tc.op, now.AddDate(0, 0, -1))
			tc.f(&o)
			o.apply = true
			out, _, err := entryRun(t, o)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrUsage, "exit 2")
			assert.Contains(t, err.Error(), tc.why)
			assert.True(t, strings.HasSuffix(err.Error(), "nothing was changed"), err.Error())
			assert.Empty(t, out)
			assert.Equal(t, before, fileBytes(t, sibling), "the ledger is as it was")
		})
	}
}

// TestBudgetEntry_DryRunIsWhatApplyWrites: each change's dry run writes
// nothing, and its JSON is what --apply then writes, but for apply, written
// and ran, which --apply's is the hand's time; --apply writes it, and the
// same command again writes nothing.
func TestBudgetEntry_DryRunIsWhatApplyWrites(t *testing.T) {
	now := time.Now().UTC()
	for _, op := range []cost.HandOp{cost.HandClose, cost.HandReattribute} {
		t.Run(string(op), func(t *testing.T) {
			sibling := entryStore(t, now.AddDate(0, 0, -3))
			before := fileBytes(t, sibling)
			o := entryOf(op, now.AddDate(0, 0, -1))
			o.jsonOutput = true
			out, _, err := entryRun(t, o)
			require.NoError(t, err)
			assert.Equal(t, before, fileBytes(t, sibling), "a dry run writes nothing")
			var dry map[string]any
			require.NoError(t, json.Unmarshal([]byte(out), &dry))
			assert.Equal(t, false, dry["apply"])

			o.apply = true
			out, _, err = entryRun(t, o)
			require.NoError(t, err)
			var wet map[string]any
			require.NoError(t, json.Unmarshal([]byte(out), &wet))
			assert.Equal(t, true, wet["apply"])
			assert.Equal(t, true, wet["written"])
			ran, err := time.Parse(time.RFC3339Nano, wet["ran"].(string))
			require.NoError(t, err)
			for _, k := range []string{"apply", "written", "ran"} {
				delete(dry, k)
				delete(wet, k)
			}
			// The totals are the gate's projection at each run's time, so a
			// sum split at another instant rounds otherwise.
			dryTotals, wetTotals := dry["totals"].([]any), wet["totals"].([]any)
			delete(dry, "totals")
			delete(wet, "totals")
			assert.Equal(t, dry, wet, "the dry run reports what --apply writes")
			require.Len(t, wetTotals, len(dryTotals))
			for i := range dryTotals {
				d, w := dryTotals[i].(map[string]any), wetTotals[i].(map[string]any)
				assert.Equal(t, d["project"], w["project"])
				assert.Equal(t, d["window"], w["window"])
				for _, side := range []string{"before", "after"} {
					for _, k := range []string{"list_cost", "net_cost", "savings"} {
						assert.InDelta(t, d[side].(map[string]any)[k], w[side].(map[string]any)[k], 1e-9, "%v %s %s", d["project"], side, k)
					}
				}
			}

			es := accrualEntryOf(t, "up-x")
			want := map[cost.HandOp]int{cost.HandClose: 1, cost.HandReattribute: 2}[op]
			require.Len(t, es, want)
			var closed int
			for _, e := range es {
				for _, c := range e.Closes {
					if c.Reason == cost.CloseHand {
						closed++
						assert.Equal(t, "counted by hand", c.Hand.Note)
						assert.True(t, ran.Equal(c.Hand.At), "the hand's time is when --apply ran: %s, %s", ran, c.Hand.At)
					}
				}
			}
			assert.Equal(t, 1, closed)

			written := fileBytes(t, sibling)
			o.jsonOutput = false
			out, _, err = entryRun(t, o)
			require.NoError(t, err)
			assert.Contains(t, out, "The ledger holds this change already, so nothing was written.")
			assert.Equal(t, written, fileBytes(t, sibling), "a repeat writes nothing")
		})
	}
}

// TestBudgetEntry_ReattributeKeepsVolumeQuotas: volume quotas count the
// legacy records, which keep their project, so a re-attribute moves cost
// alone: the gate's volume check of either project is what it was.
func TestBudgetEntry_ReattributeKeepsVolumeQuotas(t *testing.T) {
	now := time.Now().UTC()
	entryStore(t, now.AddDate(0, 0, -3))
	quota := 0.001
	for _, project := range []string{"p", "q"} {
		require.NoError(t, runBudgetSet(context.Background(), "", project, cost.BudgetLimitsUpdate{MaxVolumeGB: &quota}))
	}
	volume := func() (p, q float64) {
		t.Helper()
		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		var over *cost.VolumeQuotaExceededError
		require.ErrorAs(t, mgr.CheckProjectVolumeQuota("p", 0), &over, "p's GiB is over its quota")
		require.NoError(t, mgr.CheckProjectVolumeQuota("q", 0), "q has recorded nothing")
		return over.CurrentVolumeGB, 0
	}
	p, q := volume()
	assert.InDelta(t, 1, p, 1e-9, "the legacy record's GiB")

	o := entryOf(cost.HandReattribute, now.AddDate(0, 0, -1))
	o.apply = true
	_, _, err := entryRun(t, o)
	require.NoError(t, err)
	require.Len(t, accrualEntryOf(t, "up-x"), 2, "written")
	p2, q2 := volume()
	assert.Equal(t, p, p2, "p's volume is its legacy records'")
	assert.Equal(t, q, q2, "and q's still nothing")
}

// TestBudgetEntry_TextAndTheBudgetWarning: the text says what was changed,
// and each project's window total before and after; a re-attribute that
// puts the other project over its cost budget is warned of on stderr with
// --apply, and isn't in a dry run.
func TestBudgetEntry_TextAndTheBudgetWarning(t *testing.T) {
	now := time.Now().UTC()
	entryStore(t, now.AddDate(0, 0, -3))
	limit := 0.0001
	require.NoError(t, runBudgetSet(context.Background(), "", "q", cost.BudgetLimitsUpdate{MaxBudget: &limit}))
	o := entryOf(cost.HandReattribute, now.AddDate(0, 0, -1))
	out, stderr, err := entryRun(t, o)
	require.NoError(t, err)
	assert.Contains(t, out, `Re-attribute to project "q", by hand, of entry `)
	assert.Contains(t, out, `(project "p", upload "up-x" under "s3://b/p", in "GLACIER_IR")`)
	assert.Contains(t, out, `project "p" (lifetime window, no cost budget): `)
	assert.Contains(t, out, `project "q" (monthly, `)
	assert.Contains(t, out, ` window, a cost budget of $0.000100): $0.000000, then $`)
	assert.Contains(t, out, "over its budget")
	assert.Contains(t, out, "Dry run: nothing is written. --apply writes this change.")
	assert.NotContains(t, stderr, "warning:", "a dry run warns of nothing")

	o.apply = true
	out, stderr, err = entryRun(t, o)
	require.NoError(t, err)
	assert.Contains(t, out, "Written to the accrual ledger.")
	assert.Contains(t, stderr, `warning: project "q"'s monthly budget window total is now`)
	assert.Contains(t, stderr, "so the budget gate refuses its uploads")
}

// TestPrintEntry_AFinishedReattributeSaysWhereItsEntryCloses (#2058 review,
// M2): the text of a re-attribute that finishes one an earlier run began
// says when the entry's close is, where that isn't --at, since both projects
// count the data to then; and where another change closed the entry, that
// no close of it is written, not that --apply writes one.
func TestPrintEntry_AFinishedReattributeSaysWhereItsEntryCloses(t *testing.T) {
	at := time.Date(2027, 2, 9, 0, 0, 0, 0, time.UTC)
	end := at.AddDate(0, 0, 5)
	base := cost.HandReport{Op: cost.HandReattribute, Project: "p", To: "q", UploadID: "up-x", Location: "s3://b/p", Class: "GLACIER_IR",
		At: at, Ran: end, Note: "counted by hand", EntryID: "x", ContinuationID: "y", Opened: true}
	for name, tc := range map[string]struct {
		f       func(*cost.HandReport)
		want    []string
		notWant string
	}{
		"settled past --at": {func(r *cost.HandReport) { r.ClosesAt = end }, []string{
			"its close is at 2027-02-14T00:00:00Z, not --at", "both projects count its data from --at to then, which errs high",
			"--apply writes the entry's close."}, ""},
		"closed otherwise": {func(r *cost.HandReport) { r.ClosesAt, r.ClosedOtherwise = end, true }, []string{
			"another change closed the entry at 2027-02-14T00:00:00Z", "--apply writes no close of it."}, "--apply writes the entry's close"},
		"closed otherwise, written": {func(r *cost.HandReport) { r.ClosedOtherwise, r.Apply, r.Written = true, true, true }, []string{
			"another change closed the entry, so there is no close of it to write", "the re-attribute is no longer under way"},
			"since its continuation was written"},
		"closed otherwise, nothing written": {func(r *cost.HandReport) { r.ClosedOtherwise, r.Apply = true, true }, []string{
			"there was no close of it to write, and nothing was written"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			rep := base
			tc.f(&rep)
			var out bytes.Buffer
			printEntry(&out, rep)
			for _, w := range tc.want {
				assert.Contains(t, out.String(), w)
			}
			if tc.notWant != "" {
				assert.NotContains(t, out.String(), tc.notWant)
			}
		})
	}
}

// TestPrintEntry_AFinishedCloseSaysWhereItCloses (#2058 review, round 3):
// the text of a close that finishes one an earlier run began says when the
// entry's close is, where that isn't --at, since its storage is counted to
// then; one at --at says nothing of it.
func TestPrintEntry_AFinishedCloseSaysWhereItCloses(t *testing.T) {
	at := time.Date(2027, 2, 9, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	rep := cost.HandReport{Op: cost.HandClose, Project: "p", UploadID: "up-x", Location: "s3://b/p", Class: "GLACIER_IR",
		At: at, Ran: end, Note: "gone", EntryID: "x"}
	var out bytes.Buffer
	printEntry(&out, rep)
	assert.NotContains(t, out.String(), "not --at")
	rep.ClosesAt = end
	out.Reset()
	printEntry(&out, rep)
	assert.Contains(t, out.String(), "its close is at 2027-03-01T00:00:00Z, not --at")
	assert.Contains(t, out.String(), "counts its storage from --at to then, which errs high")
}
