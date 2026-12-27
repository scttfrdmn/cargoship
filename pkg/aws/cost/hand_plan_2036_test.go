package cost

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// #2036: `budget entry close` and `budget entry reattribute`, planned
// (planHand) and written (Manager.ChangeEntry).

// handReq is a change by hand of op of girEntry, "x", at handTime.
func handReq(op HandOp) HandRequest {
	r := HandRequest{Op: op, Project: "p", UploadID: "up-x", Location: testLocation, Class: "GLACIER_IR", At: handTime, Note: "counted by hand"}
	if op == HandReattribute {
		r.To = "q"
	}
	return r
}

// planHandOf plans req at handRan against entries, failing t on an error.
func planHandOf(t *testing.T, req HandRequest, phase handPhase, entries ...AccrualEntry) (AccrualLedger, HandReport, bool) {
	t.Helper()
	out, rep, changed, err := planHand(AccrualLedger{Entries: entries}, req, handRan, phase)
	require.NoError(t, err)
	return out, rep, changed
}

// TestPlanHand_Refusals: each change by hand that can't be made is refused,
// as ErrHandChange, saying why, and changes nothing.
func TestPlanHand_Refusals(t *testing.T) {
	x := girEntry()
	closed := girEntry()
	closed.Closes = []AccrualClose{{ID: "del", At: handTime.Add(-time.Hour), Whole: true, Reason: CloseDelete, By: "host-a"}}
	twin := girEntry()
	twin.ID = "x2"
	settled := girEntry()
	settled.AccrueFrom = day(2027, 2, 15)
	pruned := girEntry()
	pruned.StoredBytes = 10 * gib
	pruned.Closes = []AccrualClose{{ID: "prune", At: handTime.AddDate(0, 0, 1), StoredBytes: gib, RemainingBytes: 9 * gib, Reason: ClosePrune}}
	carried := girEntry()
	carried.ID, carried.Origin, carried.UploadID, carried.Location, carried.Class, carried.MinDays = "carried", AccrualCarried, CarriedForwardKey, "", config.StorageClassStandard, 0
	provisional := girEntry()
	provisional.Origin, provisional.Provisional = AccrualAdopted, &AccrualProvisional{}
	elsewhere := girEntry()
	elsewhere.ID, elsewhere.UploadID = "other", "up-other"
	half := continuationOf(girEntry(), "q", handTime.Add(-time.Hour))
	half.ID = "y-earlier"

	with := func(f func(*HandRequest)) func(HandOp) HandRequest {
		return func(op HandOp) HandRequest { r := handReq(op); f(&r); return r }
	}
	for name, tc := range map[string]struct {
		entries []AccrualEntry
		req     func(HandOp) HandRequest
		ops     []HandOp
		want    string
	}{
		"no entry matches": {[]AccrualEntry{x}, with(func(r *HandRequest) { r.UploadID = "up-none" }), nil,
			`no entry of project "p" matches upload "up-none", under "s3://b/p", in "GLACIER_IR"`},
		"another project's": {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Project, r.To = "z", "q" }), nil, `no entry of project "z" matches`},
		"another class":     {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Class = "STANDARD" }), nil, `in "STANDARD"`},
		"another location":  {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Location = "s3://b/q" }), nil, `under "s3://b/q"`},
		"with no location":  {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Location, r.NoLocation = "", true }), nil, "with no location"},
		"closed": {[]AccrualEntry{closed}, handReq, nil,
			`entry "x" isn't open: it was closed at 2027-02-08T23:00:00Z, by a close of reason "delete" by "host-a"`},
		"two open entries": {[]AccrualEntry{x, twin}, handReq, nil, `2 open entries of project "p" match`},
		"an --entry outside the selector": {[]AccrualEntry{x, elsewhere}, with(func(r *HandRequest) { r.Entry = "other" }), nil,
			`entry "other" is upload "up-other"'s, under "s3://b/p", in "GLACIER_IR", not the entry of upload "up-x"`},
		"an --entry the project hasn't": {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Entry = "nope" }), nil, `project "p" has no entry "nope"`},
		"a carried entry": {[]AccrualEntry{carried}, with(func(r *HandRequest) {
			r.Entry, r.UploadID, r.Location, r.NoLocation, r.Class = "carried", CarriedForwardKey, "", true, "STANDARD"
		}), nil,
			`entry "carried" is a carried entry`},
		"a carried entry by its selector": {[]AccrualEntry{carried}, with(func(r *HandRequest) {
			r.UploadID, r.Location, r.NoLocation, r.Class = CarriedForwardKey, "", true, "STANDARD"
		}), nil,
			`no entry of project "p" matches`},
		"a time after now": {[]AccrualEntry{x}, with(func(r *HandRequest) { r.At = handRan.Add(time.Second) }), nil,
			"--at 2027-03-01T12:00:01Z is after now (2027-03-01T12:00:00Z, the budget store's time)"},
		"a time before its start": {[]AccrualEntry{x}, with(func(r *HandRequest) { r.At = recordedAt.Add(-time.Second) }), nil,
			`--at 2027-01-09T23:59:59Z is before entry "x" was recorded (2027-01-10T00:00:00Z)`},
		"a time before its settled accrual": {[]AccrualEntry{settled}, handReq, nil,
			`--at 2027-02-09T00:00:00Z is before 2027-02-15T00:00:00Z, to which the ledger has settled entry "x"'s accrual`},
		"a time before a continuation took over": {[]AccrualEntry{continuationOf(girEntry(), "p", handTime)},
			with(func(r *HandRequest) { r.At = handTime.Add(-time.Second) }), nil,
			`--at 2027-02-08T23:59:59Z is before entry "y-x" took its data over from entry "x" (2027-02-09T00:00:00Z)`},
		"a time before its last close": {[]AccrualEntry{pruned}, handReq, nil, `is before entry "x"'s close "prune" at 2027-02-10T00:00:00Z (prune)`},
		"no time":                      {[]AccrualEntry{x}, with(func(r *HandRequest) { r.At = time.Time{} }), nil, "--at gives no time"},
		"no note":                      {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Note = "" }), nil, "--note: its note is empty"},
		"a note too long":              {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Note = strings.Repeat("n", 501) }), nil, "--note: its note is 501 characters"},
		"a note with a control character": {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Note = "a\x1bb" }), nil,
			"--note: its note holds U+001B, a control character, at character 2"},
		"no project":            {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Project = "" }), nil, "no project names the entry"},
		"no upload":             {[]AccrualEntry{x}, with(func(r *HandRequest) { r.UploadID = "" }), nil, "--upload names no upload"},
		"no class":              {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Class = "" }), nil, "--class names no storage class"},
		"no location, and none": {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Location = "" }), nil, "--location names no location"},
		"a location, and none":  {[]AccrualEntry{x}, with(func(r *HandRequest) { r.NoLocation = true }), nil, "--no-location and --location"},
		"a location that isn't": {[]AccrualEntry{x}, with(func(r *HandRequest) { r.Location = "b/p" }), nil, "--location: "},
		"no --to": {[]AccrualEntry{x}, with(func(r *HandRequest) { r.To = "" }), []HandOp{HandReattribute},
			"--to names no project to re-attribute the entry to"},
		"--to its own project": {[]AccrualEntry{x}, with(func(r *HandRequest) { r.To = "p" }), []HandOp{HandReattribute},
			`--to "p" is the entry's own project`},
		"a provisional adoption": {[]AccrualEntry{provisional}, handReq, []HandOp{HandReattribute}, `entry "x" is a provisional adoption`},
		"a half-done re-attribute": {[]AccrualEntry{x, half}, handReq, nil,
			`a re-attribute of entry "x" to project "q" from 2027-02-08T23:00:00Z is half done: its continuation "y-earlier" is written`},
	} {
		ops := tc.ops
		if ops == nil {
			ops = []HandOp{HandClose, HandReattribute}
		}
		for _, op := range ops {
			t.Run(name+", "+string(op), func(t *testing.T) {
				l := AccrualLedger{Entries: tc.entries}
				before := l.clone()
				_, _, _, err := planHand(l, tc.req(op), handRan, handAll)
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrHandChange), "a usage error: %v", err)
				assert.Contains(t, err.Error(), tc.want)
				assert.Equal(t, before, l, "nothing is changed")
			})
		}
	}
	t.Run("an --entry picks one of two", func(t *testing.T) {
		r := handReq(HandClose)
		r.Entry = "x2"
		out, rep, changed := planHandOf(t, r, handAll, x, twin)
		assert.True(t, changed)
		assert.Equal(t, "x2", rep.EntryID)
		assert.Empty(t, entryByID(t, out, "x").Closes)
	})
}

// TestPlanHand_Close: a close by hand is a whole close of reason hand at
// TIME, recording the op, when the command ran and the note, with an id of
// its own; it books the rest of the minimum, as any close does, and drops
// the entry's re-pricings at or after it, which price nothing. Planned again,
// it writes nothing.
func TestPlanHand_Close(t *testing.T) {
	x := girEntry()
	x.Repricings = []AccrualRepricing{{ID: "later", At: handTime.AddDate(0, 0, 1), Rate: liveRate(x.Rate)}}
	out, rep, changed := planHandOf(t, handReq(HandClose), handAll, x)
	require.True(t, changed)
	got := entryByID(t, out, "x")
	require.Len(t, got.Closes, 1)
	c := got.Closes[0]
	assert.Equal(t, AccrualClose{ID: handID("close", "x", handTime), At: handTime, Whole: true, Reason: CloseHand,
		Hand: AccrualHand{Op: HandClose, At: handRan, Note: "counted by hand"}}, c)
	assert.Equal(t, c.ID, rep.CloseID)
	assert.Empty(t, got.Repricings, "a re-pricing after the close prices nothing")
	want := earlyDeletion(girEntry(), 10*gib, 10, handTime)
	assertAmount(t, want.ListCost, want.NetCost, rep.EarlyDeletion, "the rest of the minimum")
	assertAmount(t, want.ListCost, want.NetCost, out.ProjectCost("p", handTime, handTime.Add(time.Second)).EarlyDeletion, "booked at TIME")
	assert.Equal(t, int64(10*gib), rep.Bytes)
	assert.Equal(t, int64(10), rep.Objects)
	assert.Len(t, out.Entries, 1, "a close opens nothing")

	again, rep, changed, err := planHand(out, handReq(HandClose), handRan, handAll)
	require.NoError(t, err)
	assert.False(t, changed, "a repeated command writes nothing")
	assert.True(t, rep.Closed)
	assert.Equal(t, out, again)
}

// liveRate is r, from the AWS Price List, 10% dearer.
func liveRate(r AccrualRate) AccrualRate {
	r.List, r.Net, r.Source = r.List*1.1, r.Net*1.1, RateLive
	return r
}

// TestPlanHand_Reattribute: a re-attribute closes the entry at TIME,
// booking no early deletion, and opens its continuation in the other
// project: the entry's Start, minimum, upload, location, class, region and
// cohort, what it stores at TIME on its basis, the rate in force then and
// its re-pricings after, accruing from TIME, with no requests. The two
// projects then count what the entry counted alone: its project to TIME,
// the other from it, the early deletion of a delete within the minimum
// included. Planned again, it writes nothing.
func TestPlanHand_Reattribute(t *testing.T) {
	end := recordedAt.AddDate(1, 0, 0)
	for _, measured := range []bool{false, true} {
		t.Run(map[bool]string{false: "priced on its raw size", true: "measured"}[measured], func(t *testing.T) {
			x := girEntry()
			if measured {
				x.StoredBytes = 8 * gib
			}
			x.Chunks = nil
			x.Repricings = []AccrualRepricing{
				{ID: "before", At: handTime.AddDate(0, 0, -1), Rate: liveRate(x.Rate)},
				{ID: "after", At: handTime.AddDate(0, 0, 1), Rate: liveRate(liveRate(x.Rate))},
			}
			out, rep, changed := planHandOf(t, handReq(HandReattribute), handAll, x)
			require.True(t, changed)
			require.Len(t, out.Entries, 2)
			closed := entryByID(t, out, "x")
			yID := continuationID("x", "q", handTime)
			assert.Equal(t, yID, rep.ContinuationID)
			require.Len(t, closed.Closes, 1)
			assert.Equal(t, AccrualClose{ID: handCloseID(handReq(HandReattribute), "x", handTime), At: handTime, Whole: true, Reason: CloseHand,
				Hand: AccrualHand{Op: HandReattribute, At: handRan, Note: "counted by hand", Entry: yID}}, closed.Closes[0])
			assert.Equal(t, []AccrualRepricing{x.Repricings[0]}, closed.Repricings, "the re-pricing after TIME is the continuation's")
			assert.Zero(t, rep.EarlyDeletion)
			assert.Zero(t, closed.Cost(recordedAt, end).EarlyDeletion, "no early deletion is booked")

			y := entryByID(t, out, yID)
			bytes := x.PricedBytes()
			want := AccrualEntry{
				ID: yID, Project: "q", UploadID: "up-x", Location: testLocation, Class: config.StorageClassGlacierIR, Region: x.Region,
				Objects: 10, Rate: x.Repricings[0].Rate, MinDays: x.MinDays, Start: recordedAt, AccrueFrom: handTime, Origin: AccrualByHand,
				Repricings: []AccrualRepricing{{ID: handID("reprice", yID, x.Repricings[1].At), At: x.Repricings[1].At, Rate: x.Repricings[1].Rate}},
				Hand:       AccrualHand{Op: HandReattribute, At: handRan, Note: "counted by hand", Entry: "x", From: handTime},
			}
			if measured {
				want.StoredBytes = bytes
			} else {
				want.RawBytes = bytes
			}
			assert.Equal(t, want, y)
			assert.Equal(t, x.measured(), y.measured(), "on its entry's basis")

			deleted := handTime.AddDate(0, 0, 20)
			alone := x
			alone.Closes = []AccrualClose{{ID: "del", At: deleted, Whole: true, Reason: CloseDelete}}
			both := out.clone()
			for i := range both.Entries {
				if both.Entries[i].ID == yID {
					both.Entries[i].Closes = []AccrualClose{{ID: "del", At: deleted, Whole: true, Reason: CloseDelete}}
				}
			}
			assertSameCost(t, alone.Cost(recordedAt, end), both.TotalCost(recordedAt, end), "the two count what x would have alone")
			assertSameCost(t, alone.Cost(recordedAt, handTime), both.ProjectCost("p", recordedAt, end), "p to TIME")
			assertSameCost(t, alone.Cost(handTime, end), both.ProjectCost("q", recordedAt, end), "q from TIME, the early deletion with it")

			again, rep, changed := planHandOf(t, handReq(HandReattribute), handAll, out.Entries...)
			assert.False(t, changed, "a repeated command writes nothing")
			assert.True(t, rep.Closed)
			assert.True(t, rep.Opened)
			assert.Equal(t, out, again)
		})
	}
}

// TestPlanHand_ReattributeIsTwoSaves: a re-attribute's first save opens
// the continuation alone, so a crash after it leaves both open, counting the
// data twice from TIME, which errs high; its second closes the entry, and
// only once the continuation is in the ledger. A plan of the whole change on
// the first's result writes only the close.
func TestPlanHand_ReattributeIsTwoSaves(t *testing.T) {
	end := recordedAt.AddDate(1, 0, 0)
	x := girEntry()
	first, rep, changed := planHandOf(t, handReq(HandReattribute), handOpen, x)
	require.True(t, changed)
	assert.False(t, rep.Opened)
	assert.Empty(t, entryByID(t, first, "x").Closes, "x stays open")
	entryByID(t, first, rep.ContinuationID)
	assert.Greater(t, first.TotalCost(recordedAt, end).Total().NetCost, AccrualLedger{Entries: []AccrualEntry{x}}.TotalCost(recordedAt, end).Total().NetCost,
		"both count the data from TIME: errs high")

	_, _, _, err := planHand(AccrualLedger{Entries: []AccrualEntry{x}}, handReq(HandReattribute), handRan, handFinish)
	require.Error(t, err, "no close before the continuation")
	assert.False(t, errors.Is(err, ErrHandChange))
	assert.Contains(t, err.Error(), "isn't in the ledger, so its close isn't written")

	assert.Len(t, first.Reattributing, 1, "the first save marks it under way")
	again, _, changed, err := planHand(first, handReq(HandReattribute), handRan, handOpen)
	require.NoError(t, err)
	assert.False(t, changed, "the first save again writes nothing")
	assert.Equal(t, first, again)

	done, rep, changed, err := planHand(first, handReq(HandReattribute), handRan, handAll)
	require.NoError(t, err)
	require.True(t, changed)
	assert.True(t, rep.Opened, "the continuation was there")
	assert.Len(t, done.Entries, 2, "not opened a second time")
	require.Len(t, entryByID(t, done, "x").Closes, 1)
	assert.Empty(t, done.Reattributing, "finished: no longer under way")
	finished, _, changed, err := planHand(first, handReq(HandReattribute), handRan, handFinish)
	require.NoError(t, err)
	require.True(t, changed)
	assert.Equal(t, done, finished)

	other := handReq(HandReattribute)
	other.To = "z"
	_, _, _, err = planHand(first, other, handRan, handAll)
	require.ErrorIs(t, err, ErrHandChange, "another --to, half done")
	assert.Contains(t, err.Error(), `a re-attribute of entry "x" to project "q" from 2027-02-09T00:00:00Z is half done`)
	_, _, _, err = planHand(done, other, handRan, handAll)
	require.ErrorIs(t, err, ErrHandChange, "another --to, done")
	assert.Contains(t, err.Error(), `entry "x" was re-attributed from 2027-02-09T00:00:00Z to project "q" already, not "z"`)
	closeIt := handReq(HandClose)
	_, _, _, err = planHand(first, closeIt, handRan, handAll)
	require.ErrorIs(t, err, ErrHandChange, "a close while a re-attribute is half done")
	assert.Contains(t, err.Error(), "is half done")
}

// TestPlanHand_TheRecordIsntAdoptedAgain: an entry of a legacy record keeps
// its project when re-attributed, so once its close settles it away, its
// project's digest drops it, and its record, still in the legacy ledger, isn't
// adopted again into either project.
func TestPlanHand_TheRecordIsntAdoptedAgain(t *testing.T) {
	rec := legacyRecord("j1", "p", "GLACIER_IR", 10*gib, recordedAt)
	x := girEntry()
	x.ID, x.Origin, x.UploadID = AccrualID(rec), AccrualFromRecord, "up-x"
	out, rep, _ := planHandOf(t, handReq(HandReattribute), handAll, x)
	settled, err := out.Settle(day(2027, 3, 1), handRan)
	require.NoError(t, err)
	require.True(t, settled.Digests["p"].dropped(x.ID), "x settles away, into p's digest")
	adopted, skipped := adoptLegacy(settled, LedgerState{Records: []CostRecord{rec}}, accrualPricer{contract: pricelist.NewContract(nil)}, handRan)
	require.Empty(t, skipped)
	ids := map[string]bool{}
	for _, e := range adopted.Entries {
		ids[e.ID] = true
	}
	assert.Equal(t, map[string]bool{rep.ContinuationID: true}, ids, "the record isn't adopted again")
	assertSameCost(t, settled.TotalCost(recordedAt, handRan.AddDate(1, 0, 0)), adopted.TotalCost(recordedAt, handRan.AddDate(1, 0, 0)), "nothing more is counted")
}

// TestManager_ChangeEntryWritesOnlyWithApply: a change by hand without
// apply writes nothing, and reports what --apply then writes, with each
// project's budget window total before and after, as the gate projects it
// (a close's early deletion is in a lifetime window's already, which keeps
// open data to its minimum's end); with apply it writes it,
// which a new load reads, on a local store and an S3 one.
// (TestBudgetEntry_ReattributeKeepsVolumeQuotas pins the volume quotas.)
func TestManager_ChangeEntryWritesOnlyWithApply(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second)
	for name, store := range map[string]func(t *testing.T) BudgetStore{
		"local": func(t *testing.T) BudgetStore { s, _ := localTestStore(t); return s },
		"s3":    func(t *testing.T) BudgetStore { isolateBudgetStore(t); return newTestS3Store(newFakeS3()) },
	} {
		for _, op := range []HandOp{HandClose, HandReattribute} {
			t.Run(name+", "+string(op), func(t *testing.T) {
				s := store(t)
				x := girEntry()
				x.Start, x.AccrueFrom = at.AddDate(0, 0, -3), at.AddDate(0, 0, -3)
				seedAccrual(t, s, x)
				m := testManager(t, s, nil)
				m.accrual.clock = func() time.Time { return at }
				req := handReq(op)
				req.At = at.AddDate(0, 0, -1)

				dry, err := m.ChangeEntry(ctx, req, false)
				require.NoError(t, err)
				assert.False(t, dry.Apply)
				assert.False(t, dry.Written)
				assert.Empty(t, storedEntry(t, s, "x").Closes, "a dry run writes nothing")
				assert.Len(t, testManager(t, s, nil).AccrualLedger().Entries, 1)

				rep, err := m.ChangeEntry(ctx, req, true)
				require.NoError(t, err)
				assert.True(t, rep.Apply)
				assert.True(t, rep.Written)
				wet := rep
				wet.Apply, wet.Written, dry.Apply, dry.Written = false, false, false, false
				assert.Equal(t, dry, wet, "the dry run reports what --apply writes")
				got := storedEntry(t, s, "x")
				require.Len(t, got.Closes, 1)
				assert.Equal(t, rep.CloseID, got.Closes[0].ID)
				assert.Equal(t, CloseHand, got.Closes[0].Reason)
				assert.Equal(t, "counted by hand", got.Closes[0].Hand.Note)
				projects := []string{"p"}
				if op == HandReattribute {
					y := storedEntry(t, s, rep.ContinuationID)
					assert.Equal(t, "q", y.Project)
					projects = append(projects, "q")
				}
				require.Len(t, rep.Totals, len(projects))
				for i, p := range projects {
					assert.Equal(t, p, rep.Totals[i].Project)
					assert.Equal(t, WindowLifetime, rep.Totals[i].Window, "no budget: lifetime")
				}
				if op == HandReattribute {
					sum := func(f func(HandTotal) pricelist.Amount) float64 {
						return f(rep.Totals[0]).NetCost + f(rep.Totals[1]).NetCost
					}
					assert.InDelta(t, sum(func(h HandTotal) pricelist.Amount { return h.Before }), sum(func(h HandTotal) pricelist.Amount { return h.After }), 1e-9,
						"the cost moves, and no more is counted")
					assert.Less(t, rep.Totals[0].After.NetCost, rep.Totals[0].Before.NetCost)
					assert.Positive(t, rep.Totals[1].After.NetCost)
				} else {
					assert.Positive(t, rep.EarlyDeletion.NetCost, "the close books the rest of the minimum")
					assert.InDelta(t, rep.Totals[0].Before.NetCost, rep.Totals[0].After.NetCost, 1e-9,
						"which a lifetime window's projection counted already, keeping open data to its minimum's end")
				}

				again, err := testManager(t, s, nil).ChangeEntry(ctx, req, true)
				require.NoError(t, err)
				assert.False(t, again.Written, "a repeat writes nothing")
				assert.True(t, again.Closed)
			})
		}
	}
}

// failAfterFirstSave is an accrual store whose saves after its first fail.
type failAfterFirstSave struct {
	accrualStore
	saves *int
}

func (s failAfterFirstSave) saveAccrual(l AccrualLedger, tok Token) error {
	*s.saves++
	if *s.saves > 1 {
		return errors.New("the store went away")
	}
	return s.accrualStore.saveAccrual(l, tok)
}

// TestManager_ChangeEntryCrashBetweenSaves: a re-attribute whose second save
// fails says what its first wrote, and leaves both entries open, which errs
// high; the same command again finishes it.
func TestManager_ChangeEntryCrashBetweenSaves(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second)
	s, _ := localTestStore(t)
	x := girEntry()
	x.Start, x.AccrueFrom = at.AddDate(0, 0, -3), at.AddDate(0, 0, -3)
	seedAccrual(t, s, x)
	m := testManager(t, s, nil)
	saves := 0
	m.accrual.store = failAfterFirstSave{accrualStore: m.accrual.store, saves: &saves}
	req := handReq(HandReattribute)
	req.At = at.AddDate(0, 0, -1)
	_, err := m.ChangeEntry(ctx, req, true)
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrHandChange), "not a usage error: something was written")
	yID := continuationID("x", "q", req.At)
	assert.Contains(t, err.Error(), `the continuation "`+yID+`" of entry "x" was written in project "q", but the entry's close wasn't`)
	assert.Contains(t, err.Error(), "run the same command again to finish it")
	assert.Empty(t, storedEntry(t, s, "x").Closes, "x stays open")
	assert.Equal(t, "q", storedEntry(t, s, yID).Project)

	rep, err := testManager(t, s, nil).ChangeEntry(ctx, req, true)
	require.NoError(t, err)
	assert.True(t, rep.Written)
	assert.True(t, rep.Opened, "the continuation was there")
	assert.Len(t, storedEntry(t, s, "x").Closes, 1)
	assert.Len(t, testManager(t, s, nil).AccrualLedger().Entries, 2)
}

// TestManager_ChangeEntryReportsWhatTheStoreHeld: a change another writer
// saved since this one's last read is found on the fresh read --apply plans
// on, and reported as made already, writing nothing; its report is that
// plan's, not the stale view's.
func TestManager_ChangeEntryReportsWhatTheStoreHeld(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second)
	for _, op := range []HandOp{HandClose, HandReattribute} {
		t.Run(string(op), func(t *testing.T) {
			s, _ := localTestStore(t)
			x := girEntry()
			x.Start, x.AccrueFrom = at.AddDate(0, 0, -3), at.AddDate(0, 0, -3)
			seedAccrual(t, s, x)
			stale := testManager(t, s, nil)
			req := handReq(op)
			req.At = at.AddDate(0, 0, -1)
			first, err := testManager(t, s, nil).ChangeEntry(ctx, req, true)
			require.NoError(t, err)
			require.True(t, first.Written)

			rep, err := stale.ChangeEntry(ctx, req, true)
			require.NoError(t, err)
			assert.False(t, rep.Written, "the change is in the store already")
			assert.True(t, rep.Closed, "and reported so")
			assert.Equal(t, op == HandReattribute, rep.Opened)
			assert.Len(t, storedEntry(t, s, "x").Closes, 1)
		})
	}
}
