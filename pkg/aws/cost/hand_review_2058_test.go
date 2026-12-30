package cost

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2036: the #2058 review's round 1.

// TestHandIDs_NameTheProject (M1): a re-attribute's continuation, and its
// close, have ids that name the project it is re-attributed to, so two of
// one entry to different projects from one --at are different entries and
// closes; a close by hand's id is as it was.
func TestHandIDs_NameTheProject(t *testing.T) {
	assert.NotEqual(t, continuationID("x", "q", handTime), continuationID("x", "r", handTime))
	q, r := handReq(HandReattribute), handReq(HandReattribute)
	r.To = "r"
	assert.NotEqual(t, handCloseID(q, "x", handTime), handCloseID(r, "x", handTime))
	assert.Equal(t, handID("close", "x", handTime), handCloseID(handReq(HandClose), "x", handTime))
}

// putHook is an s3API that runs before once, just before its nth
// PutObject.
type putHook struct {
	s3API
	mu     sync.Mutex
	puts   int
	n      int
	before func()
}

func (h *putHook) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	h.mu.Lock()
	h.puts++
	fire := h.puts == h.n
	h.mu.Unlock()
	if fire {
		h.before()
	}
	return h.s3API.PutObject(ctx, in, opts...)
}

// TestS3Manager_RacingReattributesLeaveOneContinuation (M1): re-attributes
// of "x" to q and to r, from one --at, run at once on an S3 store, which
// keeps q's and r's entries in different shards: the one to r runs to its
// end just before each write of the one to q in turn, or after all of them.
// Every way round, the ledger reads afterwards, "x" is closed once, by the
// re-attribute whose continuation is the one open, and the other is refused,
// as a usage error, writing nothing; nothing is left under way. Before, the
// two continuations had one id, each in its own project's shard, and the
// ledger couldn't be read after: the budget gate, failing closed, refused
// every upload.
func TestS3Manager_RacingReattributesLeaveOneContinuation(t *testing.T) {
	require.NotEqual(t, accrualShard("q"), accrualShard("r"), "q's and r's entries are in different shards, or the case tests nothing")
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second).AddDate(0, 0, -1)
	for n := 1; n <= 5; n++ {
		t.Run(fmt.Sprintf("the other before write %d", n), func(t *testing.T) {
			isolateBudgetStore(t)
			f := newFakeS3()
			x := girEntry()
			x.Start, x.AccrueFrom = at.AddDate(0, 0, -3), at.AddDate(0, 0, -3)
			seedAccrual(t, newTestS3Store(f), x)
			toQ, toR := handReq(HandReattribute), handReq(HandReattribute)
			toQ.At, toR.At, toR.To = at, at, "r"
			var other error
			ran := false
			hook := &putHook{s3API: f, n: n, before: func() {
				ran = true
				_, other = testManager(t, newTestS3Store(f), nil).ChangeEntry(ctx, toR, true)
			}}
			_, first := testManager(t, newS3Store(ctx, hook, "test-bucket", ".cargoship/", nil), nil).ChangeEntry(ctx, toQ, true)
			if !ran {
				_, other = testManager(t, newTestS3Store(f), nil).ChangeEntry(ctx, toR, true)
			}

			r, err := newTestS3Store(f).accrualStore().loadAccrual()
			require.NoError(t, err, "the ledger reads")
			var open []AccrualEntry
			for _, e := range r.ledger.Entries {
				if _, _, ok := e.openSize(); ok && e.Origin == AccrualByHand && e.Hand.Entry == "x" {
					open = append(open, e)
				}
			}
			require.Len(t, open, 1, "exactly one continuation is open")
			won, lost := first, other
			if open[0].Project == "r" {
				won, lost = other, first
			}
			assert.NoError(t, won)
			assert.True(t, errors.Is(lost, ErrHandChange), "the other is refused: %v", lost)
			xs := entryByID(t, r.ledger, "x")
			end, closed := xs.ClosedAt()
			assert.True(t, closed)
			assert.Equal(t, at, end)
			require.Len(t, xs.Closes, 1, "closed once")
			assert.Equal(t, open[0].ID, xs.Closes[0].Hand.Entry, "by the re-attribute whose continuation is open")
			assert.Empty(t, r.ledger.Reattributing, "nothing is left under way")
		})
	}
}

// closedOf is when l's entry id is closed, and whether it is.
func closedOf(t *testing.T, l AccrualLedger, id string) (time.Time, bool) {
	t.Helper()
	e := entryByID(t, l, id)
	return e.ClosedAt()
}

// halfDone is a ledger of x, open, and its continuation in q from handTime,
// as a re-attribute's first save leaves them.
func halfDone(x AccrualEntry) AccrualLedger {
	req := handReq(HandReattribute)
	y := continuation(x, nil, req, continuationID(x.ID, req.To, req.At), req.At, handRan)
	return AccrualLedger{Entries: []AccrualEntry{x, y}}
}

// TestPlanHand_AHalfDoneReattributeFinishesWhateverBecameOfItsEntry (M2): a
// re-attribute whose continuation was written, but not its entry's close,
// is finished by the same command, whatever became of the entry since: a
// later month's settlement took its accrual past --at, a reconcile measured
// it after --at, or closed it after --at. Its close is at the latest of
// --at, its settled point and its latest close, without checking --at
// against the entry as it is now, and the report says when (ClosesAt): both
// counted the data from --at to then, which errs high. Meanwhile any other
// change of the entry is refused, naming that command. Before, that
// command was refused too, and each refusal named the other, so nothing
// ended the double count.
func TestPlanHand_AHalfDoneReattributeFinishesWhateverBecameOfItsEntry(t *testing.T) {
	settledTo, measured := day(2027, 3, 1), handTime.AddDate(0, 0, 5)
	req := handReq(HandReattribute)
	for name, tc := range map[string]struct {
		ledger func(t *testing.T) AccrualLedger
		end    time.Time
		writes bool // its close, where the entry is still open
	}{
		"settled past --at": {func(t *testing.T) AccrualLedger {
			l, err := halfDone(girEntry()).Settle(settledTo, handRan)
			require.NoError(t, err)
			require.Equal(t, settledTo, entryByID(t, l, "x").AccrueFrom, "settled past --at, or the case tests nothing")
			return l
		}, settledTo, true},
		"measured after --at": {func(t *testing.T) AccrualLedger {
			l := halfDone(girEntry())
			l.Entries[0].Closes = []AccrualClose{{ID: "measured", At: measured, RemainingBytes: 5 * gib, RemainingObjects: 5, Reason: CloseReconcile}}
			return l
		}, measured, true},
		"closed after --at": {func(t *testing.T) AccrualLedger {
			l := halfDone(girEntry())
			l.Entries[0].Closes = []AccrualClose{{ID: "gone", At: measured, Whole: true, Reason: CloseReconcile}}
			return l
		}, measured, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := tc.ledger(t)
			require.NoError(t, l.Validate())
			if tc.writes {
				cl := handReq(HandClose)
				cl.At = tc.end.Add(time.Hour)
				_, _, _, err := planHand(l, cl, handRan, handAll)
				require.ErrorIs(t, err, ErrHandChange)
				assert.Contains(t, err.Error(), `run budget entry reattribute again with --to "q" --at 2027-02-09T00:00:00Z to finish it`,
					"another change is refused, naming the command that finishes this one")
			}
			for _, phase := range []handPhase{handAll, handFinish} {
				out, rep, changed, err := planHand(l, req, handRan, phase)
				require.NoError(t, err, "the same command finishes it")
				assert.Equal(t, tc.writes, changed)
				assert.True(t, rep.Opened)
				assert.Equal(t, tc.end, rep.ClosesAt, "both count the data from --at to then")
				assert.Equal(t, !tc.writes, rep.ClosedOtherwise, "no close to write")
				end, closed := closedOf(t, out, "x")
				require.True(t, closed)
				assert.Equal(t, tc.end, end)
				require.NoError(t, out.Validate())
				_, _, changed, err = planHand(out, req, handRan, phase)
				require.NoError(t, err, "and again")
				assert.False(t, changed, "writes nothing again")
			}
		})
	}
}

// TestPlanHand_AReattributeInterruptedInItsFirstSaveFinishes (M2, M1): a
// re-attribute whose first save wrote it under way (Reattributing), but not
// its continuation, as a crash between an S3 store's meta.json and the
// continuation's shard leaves it, refuses every other change of its entry,
// naming its command; that command, run again after a later month's
// settlement took the entry's accrual past --at, writes the continuation
// from --at, and then the entry's close at its settled point, and is no
// longer under way.
func TestPlanHand_AReattributeInterruptedInItsFirstSaveFinishes(t *testing.T) {
	req := handReq(HandReattribute)
	settledTo := day(2027, 3, 1)
	l := AccrualLedger{Entries: []AccrualEntry{girEntry()},
		Reattributing: []AccrualReattributing{{Entry: "x", Project: "p", To: "q", From: req.At, Continuation: continuationID("x", "q", req.At)}}}
	l, err := l.Settle(settledTo, handRan)
	require.NoError(t, err)
	require.Equal(t, settledTo, entryByID(t, l, "x").AccrueFrom, "settled past --at, or the case tests nothing")

	other := handReq(HandReattribute)
	other.To, other.At = "r", settledTo
	_, _, _, err = planHand(l, other, handRan, handOpen)
	require.ErrorIs(t, err, ErrHandChange)
	assert.Contains(t, err.Error(), `run budget entry reattribute again with --to "q" --at 2027-02-09T00:00:00Z to finish it`)

	opened, rep, changed, err := planHand(l, req, handRan, handOpen)
	require.NoError(t, err)
	assert.True(t, changed)
	y := entryByID(t, opened, rep.ContinuationID)
	assert.Equal(t, "q", y.Project)
	assert.Equal(t, req.At, y.Hand.From, "from --at")
	assert.Empty(t, entryByID(t, opened, "x").Closes)

	done, rep, changed, err := planHand(opened, req, handRan, handFinish)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, settledTo, rep.ClosesAt)
	end, _ := closedOf(t, done, "x")
	assert.Equal(t, settledTo, end)
	assert.Empty(t, done.Reattributing, "no longer under way")
	require.NoError(t, done.Validate())
}

// TestPlanHand_AClosedContinuationIsntHalfDone (M2): a continuation of the
// entry that is closed, such as a stray one closed by hand, is no
// re-attribute half done: the entry may be closed, or re-attributed, as if
// it weren't there. Before, it refused both, naming its own command.
func TestPlanHand_AClosedContinuationIsntHalfDone(t *testing.T) {
	x := girEntry()
	stray := handReq(HandReattribute)
	stray.To = "r"
	yr := continuation(x, nil, stray, continuationID("x", "r", stray.At), stray.At, handRan)
	yr.Closes = []AccrualClose{{ID: "stray", At: stray.At, Whole: true, Reason: CloseHand,
		Hand: AccrualHand{Op: HandClose, At: handRan, Note: "a stray continuation"}}}
	later := handTime.AddDate(0, 0, 1)
	for _, op := range []HandOp{HandClose, HandReattribute} {
		t.Run(string(op), func(t *testing.T) {
			req := handReq(op)
			req.At = later
			out, _, changed := planHandOf(t, req, handAll, x, yr)
			assert.True(t, changed)
			end, closed := closedOf(t, out, "x")
			assert.True(t, closed)
			assert.Equal(t, later, end)
		})
	}
}

// TestPlanHand_AClosedContinuationFinishesNothing (M2): a re-attribute whose
// continuation is closed, as one of two is closed by hand when underWay
// advises it, isn't finished by running it again: closing the entry too
// would leave its data counted by neither project, which errs low. It is
// refused, saying why, and once the entry is closed otherwise, saying there
// is nothing to finish. Before, the run closed the entry.
func TestPlanHand_AClosedContinuationFinishesNothing(t *testing.T) {
	x := girEntry()
	stray := handReq(HandReattribute)
	stray.To = "r"
	yr := continuation(x, nil, stray, continuationID("x", "r", stray.At), stray.At, handRan)
	yr.Closes = []AccrualClose{{ID: "stray", At: stray.At, Whole: true, Reason: CloseHand,
		Hand: AccrualHand{Op: HandClose, At: handRan, Note: "a stray continuation"}}}
	l := AccrualLedger{Entries: []AccrualEntry{x, yr}}
	_, _, _, err := planHand(l, stray, handRan, handAll)
	require.ErrorIs(t, err, ErrHandChange)
	assert.Contains(t, err.Error(), "is closed by hand, so the re-attribute isn't finished: closing the entry too would leave its data counted by neither project")

	done, _, _, err := planHand(l, handReq(HandReattribute), handRan, handAll)
	require.NoError(t, err, "the other continuation finishes")
	_, closed := closedOf(t, done, "x")
	require.True(t, closed)
	_, _, _, err = planHand(done, stray, handRan, handAll)
	require.ErrorIs(t, err, ErrHandChange)
	assert.Contains(t, err.Error(), "and so is the entry: there is nothing to finish")
}

// testReattributing is a re-attribute under way, valid.
func testReattributing() []AccrualReattributing {
	return []AccrualReattributing{{Entry: "x", Project: "p", To: "q", From: handTime, Continuation: continuationID("x", "q", handTime)}}
}

// TestAccrualLedger_ValidatesReattributing (M1): a re-attribute under way
// names its entry, the entry's project, a project other than it, its time
// and its continuation; the ledger holds them sorted by entry and
// continuation, each once.
func TestAccrualLedger_ValidatesReattributing(t *testing.T) {
	require.NoError(t, AccrualLedger{Reattributing: testReattributing()}.Validate())
	one := func(f func(*AccrualReattributing)) []AccrualReattributing {
		r := testReattributing()
		f(&r[0])
		return r
	}
	first, second := testReattributing()[0], testReattributing()[0]
	second.Continuation = continuationID("x", "r", handTime)
	second.To = "r"
	if second.Continuation < first.Continuation {
		first, second = second, first
	}
	for name, tc := range map[string]struct {
		r    []AccrualReattributing
		want string
	}{
		"no entry":        {one(func(r *AccrualReattributing) { r.Entry = "" }), "it names no entry"},
		"no project":      {one(func(r *AccrualReattributing) { r.Project = "" }), "it names no project"},
		"no project to":   {one(func(r *AccrualReattributing) { r.To = "" }), "it names no project to re-attribute it to"},
		"its own project": {one(func(r *AccrualReattributing) { r.To = "p" }), "it re-attributes it to its own project"},
		"no time":         {one(func(r *AccrualReattributing) { r.From = time.Time{} }), "it has no time"},
		"no continuation": {one(func(r *AccrualReattributing) { r.Continuation = "" }), "it names no continuation"},
		"twice":           {append(testReattributing(), testReattributing()...), "aren't sorted by entry and continuation, each once"},
		"out of order":    {[]AccrualReattributing{second, first}, "aren't sorted by entry and continuation, each once"},
	} {
		t.Run(name, func(t *testing.T) {
			err := AccrualLedger{Reattributing: tc.r}.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "re-attribute under way")
		})
	}
	both := []AccrualReattributing{first, second}
	assert.NoError(t, AccrualLedger{Reattributing: both}.Validate(), "two of one entry are read, so a ledger that holds them is never unreadable")
}

// TestAccrualLedger_KeepsReattributing (M1): a clone holds the ledger's
// re-attributes under way and shares none of them; a settle keeps each whose
// entry is open, and drops one whose entry is closed or gone, which nothing
// finishes.
func TestAccrualLedger_KeepsReattributing(t *testing.T) {
	x := girEntry()
	l := AccrualLedger{Entries: []AccrualEntry{x}, Reattributing: testReattributing()}
	c := l.clone()
	require.Equal(t, testReattributing(), c.Reattributing)
	c.Reattributing[0].To = "r"
	assert.Equal(t, testReattributing(), l.Reattributing, "the clone shares nothing")

	settled, err := l.Settle(day(2027, 3, 1), handRan)
	require.NoError(t, err)
	assert.Equal(t, testReattributing(), settled.Reattributing, "its entry is open")

	closed := l.clone()
	closed.Entries[0] = goneAt(closed.Entries[0], handTime.AddDate(0, 0, 1))
	settled, err = closed.Settle(day(2027, 2, 1), handRan)
	require.NoError(t, err)
	assert.Empty(t, settled.Reattributing, "its entry is closed")
	settled, err = AccrualLedger{Reattributing: testReattributing()}.Settle(day(2027, 2, 1), handRan)
	require.NoError(t, err)
	assert.Empty(t, settled.Reattributing, "its entry is gone")
}

// TestAccrualStores_KeepReattributing (M1): a local store's ledger file
// holds the re-attributes under way; an S3 store's meta.json does, and no
// shard; each reads them back. A shard that holds one is refused.
func TestAccrualStores_KeepReattributing(t *testing.T) {
	l := testLedger(t)
	l.Reattributing = testReattributing()
	t.Run("local", func(t *testing.T) {
		s, sibling := localTestStore(t)
		a := s.accrualStore()
		r, err := a.loadAccrual()
		require.NoError(t, err)
		require.NoError(t, a.saveAccrual(l, r.token))
		assert.Equal(t, testReattributing(), readAccrualDoc(t, sibling).Reattributing)
		got, err := a.loadAccrual()
		require.NoError(t, err)
		assert.Equal(t, testReattributing(), got.ledger.Reattributing)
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
				assert.Contains(t, string(body), `"reattributing"`, "meta.json holds them")
			} else {
				assert.NotContains(t, string(body), `"reattributing"`, "no shard does: %s", key)
			}
		}
		got, err := a.loadAccrual()
		require.NoError(t, err)
		assert.Equal(t, testReattributing(), got.ledger.Reattributing)

		key := a.shardKey(accrualShard("alpha"))
		f.objects[key], f.etags[key] = []byte(`{"format":1,"reattributing":[{"entry":"x","project":"p","to":"q","from":"2027-02-09T00:00:00Z","continuation":"c"}]}`), `"e9"`
		_, err = a.loadAccrual()
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
		assert.Contains(t, err.Error(), "re-attributes under way (reattributing), which only meta.json holds")
	})
}

// TestPlanReconcile_AttributeIsBoundedByACloseWhereTheCopyIs (L1): data
// attributed to p, and then closed by hand while it is still listed, is
// counted by no project's budget again. A later --attribute of it is no
// earlier than that close, to which p's storage of it is booked, and the
// report names that bound. Before, only the closes elsewhere bounded it, so
// TIME before p's close was accepted, and both projects counted the data
// from TIME to the close.
func TestPlanReconcile_AttributeIsBoundedByACloseWhereTheCopyIs(t *testing.T) {
	entries, listings := uncountedAt(reconcileAt)
	seen, _ := planLedger(t, AccrualLedger{Entries: entries}, ReconcileRequest{Project: "q", Listings: listings})
	attributed, rep := planLedger(t, seen, attributeReq(listings, daysBefore(5)))
	require.Equal(t, []ReconcileCode{ReconcileAttributed}, codesOf(rep))
	// #3065: after the snapshot it was attributed at, which opened its
	// entry from a listing that saw it stored.
	closedAt := reconcileAt.Add(2 * time.Hour)
	cl := HandRequest{Op: HandClose, Project: "p", UploadID: "up-a", Location: movedTo, Class: "GLACIER_IR", At: closedAt, Note: "not p's after all"}
	closed, _, _, err := planHand(attributed, cl, closedAt.Add(time.Hour), handAll)
	require.NoError(t, err)

	snap := reconcileAt.Add(24 * time.Hour)
	again, rep := planLedger(t, closed, ReconcileRequest{At: snap, Project: "q", Listings: listings})
	require.Len(t, rep.Untracked, 1)
	require.NotNil(t, rep.Untracked[0].Uncounted, "counted by no project's budget again, or the case tests nothing")
	assert.Contains(t, rep.Untracked[0].Reason, "TIME being when the copy here was made, between "+closedAt.Format(time.RFC3339)+" and ",
		"from the close here")
	for name, tc := range map[string]struct {
		at time.Time
		ok bool
	}{
		"before the close here": {closedAt.Add(-time.Hour), false},
		"at the close here":     {closedAt, true},
	} {
		t.Run(name, func(t *testing.T) {
			req := attributeReq(listings, tc.at)
			req.Project, req.At = "q", snap
			_, _, err := planReconcile(again, req, testOpen, nil)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrAttribute)
			assert.Contains(t, err.Error(), `it isn't between `+closedAt.Format(time.RFC3339)+`, the latest close of its upload's entries here in "GLACIER_IR"`)
		})
	}
}

// TestPlanReconcile_ASightingOutlivesItsSourcesSettling (L2): once the
// entries the F4 copy may be a copy of settle away, the copy is plain
// untracked, and its first sighting is kept: nothing attributed it, counted
// it, or saw it gone. The first run with --adopt adopts it from that
// sighting, the earliest time it is known to have been there, not from its
// own snapshot, and then removes it. Before, the sighting was removed, and
// the adoption dated from the snapshot, so the wait went uncounted.
func TestPlanReconcile_ASightingOutlivesItsSourcesSettling(t *testing.T) {
	entries, listings := uncountedAt(reconcileAt)
	seen, _ := planLedger(t, AccrualLedger{Entries: entries}, ReconcileRequest{Listings: listings})
	require.Len(t, seen.Sightings, 1)
	later := day(2027, 5, 2)
	settled, err := seen.Settle(SettlementBoundary(later), later)
	require.NoError(t, err)
	require.Empty(t, settled.Entries, "the sources settled away, or the case tests nothing")

	kept, rep := planLedger(t, settled, ReconcileRequest{At: later, Listings: listings})
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, ReconcileUntracked, rep.Untracked[0].Code, "plain untracked now")
	assert.Equal(t, seen.Sightings, kept.Sightings, "its first sighting is kept")
	assert.Zero(t, rep.SightingsRemoved)

	adopted, rep := planLedger(t, kept, ReconcileRequest{At: later, Project: "p", Adopt: true, Listings: listings})
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
	e := entryByID(t, adopted, rep.Changes[0].EntryID)
	assert.Equal(t, reconcileAt, e.Start, "adopted from its first sighting")
	assert.Equal(t, reconcileAt, rep.Changes[0].At)
	assert.Contains(t, rep.Changes[0].Detail, "first listed here at 2027-03-01T12:00:00Z")
	assert.Empty(t, adopted.Sightings, "counted now: removed")
	require.NoError(t, adopted.Validate())
}
