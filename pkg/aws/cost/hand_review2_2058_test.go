package cost

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2036: the #2058 review's round 2.

// TestPlanHand_AClosedContinuationsMarkerIsntADeadEnd (1): a re-attribute's
// first save lands, its second never runs, and its continuation is closed
// by hand instead. Once the continuation settles into q's digest, the
// marker is dropped with it, since nothing is left to finish: the entry can
// be closed, or re-attributed elsewhere, by hand, and the command that would
// have finished it says why it can't. Before, the marker was kept while the
// entry was open, and blocked every change of it again once its
// continuation left the ledger, each refusal naming the other.
func TestPlanHand_AClosedContinuationsMarkerIsntADeadEnd(t *testing.T) {
	first, _, _, err := planHand(AccrualLedger{Entries: []AccrualEntry{girEntry()}}, handReq(HandReattribute), handRan, handOpen)
	require.NoError(t, err)
	require.Len(t, first.Reattributing, 1)
	yID := continuationID("x", "q", handTime)
	closeY := HandRequest{Op: HandClose, Project: "q", UploadID: "up-x", Location: testLocation, Class: "GLACIER_IR",
		At: handTime.AddDate(0, 0, 1), Note: "not q's after all"}
	closed, _, _, err := planHand(first, closeY, handRan, handAll)
	require.NoError(t, err, "the continuation is closed by hand, not finished")

	boundary := day(2027, 3, 1)
	settled, err := closed.Settle(boundary, handRan)
	require.NoError(t, err)
	require.True(t, settled.Digests["q"].dropped(yID), "the continuation settled into q's digest, or the case tests nothing")
	assert.Empty(t, settled.Reattributing, "nothing is left to finish")

	closeX := handReq(HandClose)
	closeX.At = boundary
	toR := handReq(HandReattribute)
	toR.To, toR.At = "r", boundary
	for _, req := range []HandRequest{closeX, toR} {
		_, _, _, err := planHand(settled, req, handRan, handAll)
		require.NoError(t, err, "%s: x can be changed by hand", req.Op)
	}
	_, _, _, err = planHand(settled, handReq(HandReattribute), handRan, handAll)
	require.ErrorIs(t, err, ErrHandChange)
	assert.Contains(t, err.Error(), "is closed")
}

// TestPlanHand_AMarkerWhoseContinuationSettledAwayIsWritten (1): a marker
// whose continuation is in its project's digest, as a ledger settled before
// the marker was dropped holds it, doesn't refuse the entry's changes: its
// continuation was written. Before, only one in the ledger's entries was,
// so it refused them as under way.
func TestPlanHand_AMarkerWhoseContinuationSettledAwayIsWritten(t *testing.T) {
	first, _, _, err := planHand(AccrualLedger{Entries: []AccrualEntry{girEntry()}}, handReq(HandReattribute), handRan, handOpen)
	require.NoError(t, err)
	closeY := HandRequest{Op: HandClose, Project: "q", UploadID: "up-x", Location: testLocation, Class: "GLACIER_IR",
		At: handTime.AddDate(0, 0, 1), Note: "not q's after all"}
	closed, _, _, err := planHand(first, closeY, handRan, handAll)
	require.NoError(t, err)
	settled, err := closed.Settle(day(2027, 3, 1), handRan)
	require.NoError(t, err)
	settled.Reattributing = first.Reattributing // as kept before
	require.NoError(t, settled.Validate())
	closeX := handReq(HandClose)
	closeX.At = day(2027, 3, 1)
	_, _, _, err = planHand(settled, closeX, handRan, handAll)
	require.NoError(t, err, "its continuation was written")
}

// TestPlanHand_AContinuationClosedByAListingFinishes (3): a half-done
// re-attribute whose continuation a reconcile or a delete closed, its data
// gone, finishes: the entry is closed at --at by the re-attribute's own
// close, which books no early deletion, so the continuation's close books
// the rest of the minimum once, and the two count what the entry alone
// would have. Before, it was refused, advising a close by hand, which books
// the rest of the minimum a second time. One closed by hand, whose data may
// still be listed, is still refused, and the advice says what a close then
// books.
func TestPlanHand_AContinuationClosedByAListingFinishes(t *testing.T) {
	gone := handTime.AddDate(0, 0, 5)
	end := recordedAt.AddDate(1, 0, 0)
	for name, reason := range map[string]CloseReason{"gone": CloseReconcile, "deleted": CloseDelete} {
		t.Run(name, func(t *testing.T) {
			l := halfDone(girEntry())
			l.Reattributing = testReattributing()
			l.Entries[1].Closes = []AccrualClose{{ID: "gone", At: gone, Whole: true, Reason: reason}}
			require.NoError(t, l.Validate())
			out, rep, changed, err := planHand(l, handReq(HandReattribute), handRan, handAll)
			require.NoError(t, err, "it finishes")
			assert.True(t, changed)
			assert.True(t, rep.Opened)
			x := entryByID(t, out, "x")
			require.Len(t, x.Closes, 1)
			assert.True(t, x.Closes[0].transfers(), "the re-attribute's own close, which books no early deletion")
			assert.Equal(t, handTime, x.Closes[0].At)
			assert.Empty(t, out.Reattributing)
			require.NoError(t, out.Validate())

			alone := girEntry()
			alone.Closes = []AccrualClose{{ID: "gone", At: gone, Whole: true, Reason: reason}}
			assertSameCost(t, alone.Cost(recordedAt, end), out.TotalCost(recordedAt, end), "what the entry alone would have counted")
		})
	}
	t.Run("by hand", func(t *testing.T) {
		l := halfDone(girEntry())
		l.Entries[1].Closes = []AccrualClose{{ID: "hand", At: gone, Whole: true, Reason: CloseHand,
			Hand: AccrualHand{Op: HandClose, At: handRan, Note: "not q's"}}}
		require.NoError(t, l.Validate())
		_, _, _, err := planHand(l, handReq(HandReattribute), handRan, handAll)
		require.ErrorIs(t, err, ErrHandChange)
		assert.Contains(t, err.Error(), "closing the entry too would leave its data counted by neither project")
		assert.Contains(t, err.Error(), "books the rest of its minimum again")
	})
}

// TestPlanReconcile_MovedAtIsBoundedByACloseWhereTheCopyIs (2): a copy
// booked into p by --moved-at, and then closed by hand while it is still
// listed, is p's by its class again. A later --moved-at of it is no earlier
// than that close, to which p's storage of it is booked, and the report
// names that bound. Before, only the closes elsewhere bounded it, so TIME
// before the close was accepted, and two of p's entries counted the copy
// from TIME to the close.
func TestPlanReconcile_MovedAtIsBoundedByACloseWhereTheCopyIs(t *testing.T) {
	a, listings := replicatedA()
	gone := AccrualLedger{Entries: []AccrualEntry{goneAt(a, daysBefore(10))}}
	booked, rep := planLedger(t, gone, ReconcileRequest{Project: "p", Adopt: true, Listings: listings,
		MovedAt: map[string]time.Time{"up-a": daysBefore(5)}})
	require.Equal(t, []ReconcileCode{ReconcileMovedOpened}, codesOf(rep))
	// #3065: after the snapshot the copy was booked at, which opened its
	// entry from a listing that saw it stored.
	closedAt := reconcileAt.Add(2 * time.Hour)
	cl := HandRequest{Op: HandClose, Project: "p", UploadID: "up-a", Location: movedTo, Class: "GLACIER_IR", At: closedAt,
		Note: "closed by hand while still listed"}
	closed, _, _, err := planHand(booked, cl, closedAt.Add(time.Hour), handAll)
	require.NoError(t, err)

	snap := reconcileAt.Add(24 * time.Hour)
	_, rep = planLedger(t, closed, ReconcileRequest{At: snap, Project: "p", Listings: listings})
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, ReconcileReplica, rep.Untracked[0].Code, "p's by its class again, or the case tests nothing")
	assert.Contains(t, rep.Untracked[0].Reason, "at or after "+closedAt.Format(time.RFC3339), "the advice names the close here")
	for name, tc := range map[string]struct {
		at time.Time
		ok bool
	}{
		"before the close here": {closedAt.Add(-time.Hour), false},
		"at the close here":     {closedAt, true},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := planReconcile(closed, ReconcileRequest{Project: "p", Adopt: true, At: snap, Listings: listings,
				MinAge: DefaultReconcileMinAge, MovedAt: map[string]time.Time{"up-a": tc.at}}, testOpen, nil)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrMovedAt)
			assert.Contains(t, err.Error(), `it isn't between `+closedAt.Format(time.RFC3339)+`, the latest close of its upload's entries under "`+
				movedTo+`" in "GLACIER_IR"`)
		})
	}
}

// TestS3Manager_AHandCloseAndAReattributeSerialize (4): a close by hand of
// "x" and a re-attribute of it run at once on an S3 store, the one running
// to its end just before each write of the other in turn, or after all of
// them. Every way round, the ledger reads, "x" is closed once, the other is
// refused as a usage error, and no continuation counts the data beside a
// close by hand. Before, a close made just before the re-attribute's first
// write wasn't seen, since a close by hand didn't write meta.json: both were
// made, and the continuation counted the data on beside the closed entry.
// It runs on the fake S3, on one whose every response carries S3's Date, as
// S3's do, so each save settles, and on the Substrate emulator (#2058
// review, round 3): at 3f07057d, the close's own save's settle dropped its
// mark, so where saves settle, it wrote no meta.json again.
func TestS3Manager_AHandCloseAndAReattributeSerialize(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second).AddDate(0, 0, -1)
	for store, mk := range serializeStores() {
		for _, inside := range []HandOp{HandClose, HandReattribute} {
			for n := 1; n <= 5; n++ {
				t.Run(fmt.Sprintf("%s: the %s before write %d of the other", store, inside, n), func(t *testing.T) {
					f := mk(t)
					x := girEntry()
					x.Start, x.AccrueFrom = at.AddDate(0, 0, -3), at.AddDate(0, 0, -3)
					seedAccrual(t, f.store(f.api), x)
					cl, re := handReq(HandClose), handReq(HandReattribute)
					cl.At, re.At = at, at
					inner, outer := cl, re
					if inside == HandReattribute {
						inner, outer = re, cl
					}
					var innerErr error
					ran := false
					hook := &putHook{s3API: f.api, n: n, before: func() {
						ran = true
						_, innerErr = testManager(t, f.store(f.api), nil).ChangeEntry(ctx, inner, true)
					}}
					_, outerErr := testManager(t, f.store(hook), nil).ChangeEntry(ctx, outer, true)
					if !ran {
						_, innerErr = testManager(t, f.store(f.api), nil).ChangeEntry(ctx, inner, true)
					}
					errs := map[HandOp]error{inner.Op: innerErr, outer.Op: outerErr}

					r, err := f.store(f.api).accrualStore().loadAccrual()
					require.NoError(t, err, "the ledger reads")
					var open []AccrualEntry
					for _, e := range r.ledger.Entries {
						if _, _, ok := e.openSize(); ok && e.Origin == AccrualByHand && e.Hand.Entry == "x" {
							open = append(open, e)
						}
					}
					xs := entryByID(t, r.ledger, "x")
					require.Len(t, xs.Closes, 1, "closed once")
					won, lost := HandClose, HandReattribute
					if xs.Closes[0].transfers() {
						won, lost = HandReattribute, HandClose
						assert.Len(t, open, 1, "the re-attribute's continuation")
					} else {
						assert.Empty(t, open, "no continuation counts the data beside the close by hand")
					}
					assert.NoError(t, errs[won], "the %s is made", won)
					assert.True(t, errors.Is(errs[lost], ErrHandChange), "the %s is refused: %v", lost, errs[lost])
					assert.Empty(t, r.ledger.Reattributing, "no re-attribute is left under way")
				})
			}
		}
	}
}

// testClosing is a close by hand under way, valid.
func testClosing() []AccrualClosing {
	return []AccrualClosing{{Entry: "x", Project: "p", At: handTime, Close: handCloseID(handReq(HandClose), "x", handTime)}}
}

// TestPlanHand_ACloseUnderWayRefusesOtherChanges (4): a close by hand
// writes itself under way in the ledger (Closing) with the entry's close,
// in one save, which an S3 store writes meta.json first. While its entry is
// open, so the close's own write is still to land, a re-attribute or
// another close of it is refused, naming the command that finishes it; that
// command writes the close. A marker is dropped by a later save that finds
// its entry closed, not by the save that closes it.
func TestPlanHand_ACloseUnderWayRefusesOtherChanges(t *testing.T) {
	out, _, changed := planHandOf(t, handReq(HandClose), handAll, girEntry())
	require.True(t, changed)
	assert.Equal(t, testClosing(), out.Closing, "the close is written under way, with the entry's close")

	under := AccrualLedger{Entries: []AccrualEntry{girEntry()}, Closing: testClosing()}
	require.NoError(t, under.Validate())
	other := handReq(HandClose)
	other.At = handTime.Add(time.Hour)
	for _, req := range []HandRequest{handReq(HandReattribute), other} {
		_, _, _, err := planHand(under, req, handRan, handAll)
		require.ErrorIs(t, err, ErrHandChange, "%s", req.Op)
		assert.Contains(t, err.Error(), `a close by hand of entry "x" at 2027-02-09T00:00:00Z is under way`)
		assert.Contains(t, err.Error(), "run budget entry close again with --at 2027-02-09T00:00:00Z to finish it")
	}
	done, _, changed, err := planHand(under, handReq(HandClose), handRan, handAll)
	require.NoError(t, err, "the close's own command finishes it")
	assert.True(t, changed)
	end, closed := closedOf(t, done, "x")
	require.True(t, closed)
	assert.Equal(t, handTime, end)
	assert.Equal(t, testClosing(), done.Closing, "kept by the save that closes its entry")

	w := girEntry()
	w.ID, w.UploadID = "w", "up-w"
	later := done.clone()
	later.Entries = append(later.Entries, w)
	closeW := handReq(HandClose)
	closeW.UploadID = "up-w"
	next, _, _, err := planHand(later, closeW, handRan, handAll)
	require.NoError(t, err)
	require.Len(t, next.Closing, 1, "x's is dropped by a later save, which finds x closed")
	assert.Equal(t, "w", next.Closing[0].Entry)
}

// TestAccrualLedger_ValidatesClosing (4): a close under way names its
// entry, the entry's project, its time and its close; the ledger holds them
// sorted by entry and close, each once.
func TestAccrualLedger_ValidatesClosing(t *testing.T) {
	require.NoError(t, AccrualLedger{Closing: testClosing()}.Validate())
	one := func(f func(*AccrualClosing)) []AccrualClosing {
		c := testClosing()
		f(&c[0])
		return c
	}
	first, second := testClosing()[0], testClosing()[0]
	second.At, second.Close = handTime.Add(time.Hour), handCloseID(handReq(HandClose), "x", handTime.Add(time.Hour))
	if second.Close < first.Close {
		first, second = second, first
	}
	for name, tc := range map[string]struct {
		c    []AccrualClosing
		want string
	}{
		"no entry":     {one(func(c *AccrualClosing) { c.Entry = "" }), "it names no entry"},
		"no project":   {one(func(c *AccrualClosing) { c.Project = "" }), "it names no project"},
		"no time":      {one(func(c *AccrualClosing) { c.At = time.Time{} }), "it has no time"},
		"no close":     {one(func(c *AccrualClosing) { c.Close = "" }), "it names no close"},
		"twice":        {append(testClosing(), testClosing()...), "aren't sorted by entry and close, each once"},
		"out of order": {[]AccrualClosing{second, first}, "aren't sorted by entry and close, each once"},
	} {
		t.Run(name, func(t *testing.T) {
			err := AccrualLedger{Closing: tc.c}.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "close by hand under way")
		})
	}
	assert.NoError(t, AccrualLedger{Closing: []AccrualClosing{first, second}}.Validate())
}

// TestAccrualLedger_KeepsClosing (4): a clone holds the ledger's closes
// under way and shares none of them; a settle keeps each, whether its entry
// is open, closed or gone (#2058 review, round 3): a close's own save
// settles a ledger whose entry is closed already, and must keep its mark
// to write meta.json. A later change by hand drops it (doneClosing).
func TestAccrualLedger_KeepsClosing(t *testing.T) {
	l := AccrualLedger{Entries: []AccrualEntry{girEntry()}, Closing: testClosing()}
	c := l.clone()
	require.Equal(t, testClosing(), c.Closing)
	c.Closing[0].Project = "r"
	assert.Equal(t, testClosing(), l.Closing, "the clone shares nothing")

	settled, err := l.Settle(day(2027, 3, 1), handRan)
	require.NoError(t, err)
	assert.Equal(t, testClosing(), settled.Closing, "its entry is open")

	closed := l.clone()
	closed.Entries[0] = goneAt(closed.Entries[0], handTime.AddDate(0, 0, 1))
	settled, err = closed.Settle(day(2027, 2, 1), handRan)
	require.NoError(t, err)
	assert.Equal(t, testClosing(), settled.Closing, "its entry is closed")
	settled, err = AccrualLedger{Closing: testClosing()}.Settle(day(2027, 2, 1), handRan)
	require.NoError(t, err)
	assert.Equal(t, testClosing(), settled.Closing, "its entry is gone")
}

// TestAccrualStores_KeepClosing (4): a local store's ledger file holds the
// closes under way; an S3 store's meta.json does, and no shard; each reads
// them back. A shard that holds one is refused.
func TestAccrualStores_KeepClosing(t *testing.T) {
	l := testLedger(t)
	l.Closing = testClosing()
	t.Run("local", func(t *testing.T) {
		s, sibling := localTestStore(t)
		a := s.accrualStore()
		r, err := a.loadAccrual()
		require.NoError(t, err)
		require.NoError(t, a.saveAccrual(l, r.token))
		assert.Equal(t, testClosing(), readAccrualDoc(t, sibling).Closing)
		got, err := a.loadAccrual()
		require.NoError(t, err)
		assert.Equal(t, testClosing(), got.ledger.Closing)
	})
	t.Run("s3", func(t *testing.T) {
		f := newFakeS3()
		mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
		a := newS3Store(context.Background(), f, "test-bucket", "team/", &mirror).accrualStore().(*s3AccrualStore)
		r, err := a.loadAccrual()
		require.NoError(t, err)
		require.NoError(t, a.saveAccrual(l, r.token))
		for key, body := range accrualObjectsOf(f) {
			if key == a.metaKey() {
				assert.Contains(t, string(body), `"closing"`, "meta.json holds them")
			} else {
				assert.NotContains(t, string(body), `"closing"`, "no shard does: %s", key)
			}
		}
		got, err := a.loadAccrual()
		require.NoError(t, err)
		assert.Equal(t, testClosing(), got.ledger.Closing)

		key := a.shardKey(accrualShard("alpha"))
		f.objects[key], f.etags[key] = []byte(`{"format":1,"closing":[{"entry":"x","project":"p","at":"2027-02-09T00:00:00Z","close":"c"}]}`), `"e9"`
		_, err = a.loadAccrual()
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
		assert.Contains(t, err.Error(), "closes by hand under way (closing), which only meta.json holds")
	})
}
