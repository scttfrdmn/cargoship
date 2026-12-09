package cost

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// TestManager_RecordDeletion: a deletion's closes are saved, dated at the
// store's time, on either store, and a later load reads them. The same
// deletion again closes nothing more, and writes nothing (#1473).
func TestManager_RecordDeletion(t *testing.T) {
	ctx := context.Background()
	start := time.Now().UTC().AddDate(0, 0, -10).Truncate(time.Second)
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	e.Start, e.AccrueFrom = start, start
	for name, store := range map[string]func(t *testing.T) BudgetStore{
		"local": func(t *testing.T) BudgetStore { s, _ := localTestStore(t); return s },
		"s3":    func(t *testing.T) BudgetStore { isolateBudgetStore(t); return newTestS3Store(newFakeS3()) },
	} {
		t.Run(name, func(t *testing.T) {
			s := store(t)
			seedAccrual(t, s, e)
			m := testManager(t, s, nil)
			before := time.Now().UTC()
			rep, err := m.RecordDeletion(ctx, wholeDeletion(e.UploadID))
			require.NoError(t, err)
			require.Equal(t, []DeletionCode{DeletionClosed}, closedCodes(rep))
			assert.True(t, rep.Written)
			assert.Positive(t, rep.Closed[0].EarlyDeletion.NetCost, "within GLACIER_IR's 90 days")
			assert.WithinRange(t, rep.At, before.Add(-time.Minute), time.Now().UTC().Add(time.Minute), "the store's time")

			got := storedEntry(t, s, e.ID)
			require.Len(t, got.Closes, 1)
			assert.Equal(t, rep.Closed[0].CloseID, got.Closes[0].ID)
			assert.Equal(t, CloseDelete, got.Closes[0].Reason)
			assert.Equal(t, rep.At, got.Closes[0].At.UTC())

			rep, err = testManager(t, s, nil).RecordDeletion(ctx, wholeDeletion(e.UploadID))
			require.NoError(t, err)
			assert.Empty(t, rep.Closed)
			assert.False(t, rep.Written, "nothing to close, nothing written")
			assert.Len(t, storedEntry(t, s, e.ID).Closes, 1)
		})
	}
}

// TestManager_RecordDeletionReplansOnAFreshRead: a deletion whose save loses
// to another writer's plans again on the fresh read. A close another writer
// saved meanwhile is seen, and the entry isn't closed a second time.
func TestManager_RecordDeletionReplansOnAFreshRead(t *testing.T) {
	start := time.Now().UTC().AddDate(0, 0, -10).Truncate(time.Second)
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	e.Start, e.AccrueFrom = start, start
	other := AccrualClose{ID: "scuttled", At: time.Now().UTC().Add(-time.Hour), Whole: true, Reason: CloseScuttle}
	store, _ := localTestStore(t)
	seedAccrual(t, store, e)
	m := testManager(t, store, nil)
	m.accrual.store = interleavingStore{accrualStore: m.accrual.store, done: &atomic.Bool{}, change: func(l AccrualLedger) AccrualLedger {
		for i := range l.Entries {
			if l.Entries[i].ID == e.ID {
				l.Entries[i].Closes = append(l.Entries[i].Closes, other)
			}
		}
		return l
	}}

	rep, err := m.RecordDeletion(context.Background(), wholeDeletion(e.UploadID))
	require.NoError(t, err)
	assert.Empty(t, rep.Closed, "the fresh read has it closed")
	assert.False(t, rep.Written)
	assert.Equal(t, []AccrualClose{other}, storedEntry(t, store, e.ID).Closes, "closed once, by the other writer")
}

// TestManager_RecordDeletionAfterAReconcile: a prune deletes 4 of 10 GiB of
// GLACIER_IR, a reconcile lists what it left and corrects the entry to 6
// GiB, and then the prune records itself, as a call site does. The entry
// is already what the prune left, so the deletion closes nothing, and the 4
// GiB's minimum is booked once, by the reconcile (#1913 review, I-1).
func TestManager_RecordDeletionAfterAReconcile(t *testing.T) {
	ctx := context.Background()
	start := time.Now().UTC().AddDate(0, 0, -10).Truncate(time.Second)
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	e.Start, e.AccrueFrom = start, start
	store, _ := localTestStore(t)
	seedAccrual(t, store, e)
	m := testManager(t, store, nil)

	at := m.ReconcileSnapshot()
	rec, err := m.Reconcile(ctx, ReconcileRequest{At: at, MinAge: DefaultReconcileMinAge, Listings: []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{e.UploadID: storedUpload(dataIn("GLACIER_IR", 6*gib, 6))}),
	}}, true)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileResized}, codesOf(rec))

	rep, err := m.RecordDeletion(ctx, partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"GLACIER_IR": {DeletedBytes: 4 * gib, DeletedObjects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6},
	}))
	require.NoError(t, err)
	assert.Empty(t, rep.Closed)
	assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(rep))
	assert.False(t, rep.Written)
	got := storedEntry(t, store, e.ID)
	require.Len(t, got.Closes, 1, "the reconcile's correction only")
	want := earlyDeletionOf(e, 4*gib, 4, at)
	assertAmount(t, want.ListCost, want.NetCost, got.earlyDeletionBooked(), "the 4 GiB's rest of the minimum, once")
}

// TestManager_RecordDeletionRefuses: a ledger this build can't read is
// neither planned nor written, and a deletion that doesn't say what it
// deleted is refused before the store is read.
func TestManager_RecordDeletionRefuses(t *testing.T) {
	store, sibling := localTestStore(t)
	require.NoError(t, os.WriteFile(sibling, []byte(`{"format": 2}`), 0o600))
	m := testManager(t, store, nil)
	_, err := m.RecordDeletion(context.Background(), wholeDeletion("up-a"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the accrual ledger can't be used")
	data, err := os.ReadFile(sibling)
	require.NoError(t, err)
	assert.Equal(t, `{"format": 2}`, string(data), "kept as found")

	bad := wholeDeletion("up-a")
	bad.Location = ""
	_, err = m.RecordDeletion(context.Background(), bad)
	assert.ErrorContains(t, err, "no location")
}

// TestManager_BudgetOverruns: the cost budgets an amount booked takes, or
// leaves, over their limits, judged on net cost in each budget's window, as
// `budget status` gives it (#1941 review, Q1). One booked nothing, or with no
// cost limit, isn't judged.
func TestManager_BudgetOverruns(t *testing.T) {
	start := overrunsAt.AddDate(0, 0, -10)
	entry := func(id, project string) AccrualEntry {
		e := locatedEntry(id, project, config.StorageClassGlacierIR, gib, gib, 1)
		e.Start, e.AccrueFrom = start, start
		return e
	}
	store, _ := localTestStore(t)
	seedAccrual(t, store, entry("a", "p"), entry("b", "q"), entry("c", "r"))
	m := testManager(t, store, nil)
	for _, p := range []string{"p", "q"} {
		require.NoError(t, m.SetProjectBudget(p, 1000, 0, 0, 0))
	}
	require.NoError(t, m.SetProjectBudget("r", 0, 1, 0, 0)) // a volume quota, no cost limit
	require.NoError(t, m.SetGlobalBudget(1000, 0, 0, 0))
	tick := pinAccrualClock(t, m, overrunsAt)
	was := windowAccrued(t, m, "p").NetCost
	require.Positive(t, was, "ten days of GLACIER_IR")

	var bookings []Booking
	booked := map[string]pricelist.Amount{}
	for _, up := range []string{"up-a", "up-c"} {
		tick()
		rep, err := m.RecordDeletion(context.Background(), wholeDeletion(up))
		require.NoError(t, err)
		require.Len(t, rep.Closed, 1)
		c := rep.Closed[0]
		require.Positive(t, c.EarlyDeletion.NetCost, "within GLACIER_IR's 90 days")
		bookings = append(bookings, Booking{Project: c.Project, At: rep.At, Amount: c.EarlyDeletion})
		booked[c.Project] = c.EarlyDeletion
	}
	tick()
	early := booked["p"]
	assert.Empty(t, m.BudgetOverruns(bookings), "within every limit")

	// p's limit is between what it had accrued and what it has now; q's, which
	// was booked nothing, and the global one are under what they had.
	require.NoError(t, m.SetProjectBudget("p", was+early.NetCost/2, 0, 0, 0))
	require.NoError(t, m.SetProjectBudget("q", 0.000001, 0, 0, 0))
	require.NoError(t, m.SetGlobalBudget(0.000001, 0, 0, 0))
	got := m.BudgetOverruns(bookings)
	require.Len(t, got, 2)
	p, global := got[0], got[1]
	assert.Equal(t, "p", p.Project)
	assert.Equal(t, was+early.NetCost/2, p.Limit)
	assert.Equal(t, early, p.Booked)
	assert.InDelta(t, windowAccrued(t, m, "p").NetCost, p.Accrued.NetCost, 1e-9, "what budget status gives")
	assert.True(t, p.Crossed, "it took p over")
	assert.Empty(t, global.Project)
	assert.Equal(t, 0.000001, global.Limit)
	assert.Equal(t, early.Plus(booked["r"]), global.Booked, "every project's, r's with no cost limit too")
	assert.InDelta(t, m.GetGlobalTeamBudgetStatus().WindowAccrued.NetCost, global.Accrued.NetCost, 1e-9)
	assert.False(t, global.Crossed, "it was over before")

	assert.Empty(t, m.BudgetOverruns([]Booking{{Project: "q", At: time.Now()}}), "booked nothing")
}

// windowAccrued is what project's budget window has accrued, as `budget
// status` gives it.
func windowAccrued(t *testing.T, m *Manager, project string) pricelist.Amount {
	t.Helper()
	st, err := m.GetProjectBudgetStatus(project)
	require.NoError(t, err)
	require.NotNil(t, st.WindowAccrued)
	return *st.WindowAccrued
}

// overrunsAt is when the overrun tests pin the accrual clock (#2117): the
// middle of a month, so a deletion and the read after it are in one monthly
// window (a new budget's), and the entries' ten days are in it too. On the
// wall clock a deletion just before a UTC month ends, read just after,
// booked its early deletion in the window that ended, and the read's
// window, the new month's, held none of it.
var overrunsAt = time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)

// pinAccrualClock pins the clock of m's accrual book, and of its local
// store, at at, and returns tick, which moves it on a second (#2117). The
// book dates a deletion by it and totals a budget window to it, over [its
// start, now): a window totalled at the instant of a deletion doesn't hold
// the early deletion the deletion booked then. On the wall clock, which
// .UTC() reads without its monotonic part, a read just after a deletion
// can get the deletion's instant, as Windows' clock moves in steps, and the
// read then missed the booking. A test ticks between a deletion and the
// read after it, as time passes between them on a finer clock.
func pinAccrualClock(t *testing.T, m *Manager, at time.Time) (tick func()) {
	t.Helper()
	var now atomic.Int64
	now.Store(at.UnixNano())
	clock := func() time.Time { return time.Unix(0, now.Load()).UTC() }
	b := m.accrual
	s, ok := b.store.(*localAccrualStore)
	require.True(t, ok, "a local accrual store")
	b.mu.Lock()
	defer b.mu.Unlock()
	// One clock for both, so no skew: the load as m was made measured the
	// wall clock's, which would put every time off by it.
	b.clock, s.clock, b.skew = clock, clock, 0
	return func() { now.Add(int64(time.Second)) }
}

// TestManager_BudgetOverrunsInTheWindowOnly: an amount booked outside a
// budget's window isn't in its window's total, so a fixed window that has
// ended, or hasn't started, isn't judged by it (#1941 review r3, F2). The
// window that ended had accrued over the limit, which the booking didn't do.
func TestManager_BudgetOverrunsInTheWindowOnly(t *testing.T) {
	now := overrunsAt
	day := func(d int) time.Time { return utcDay(now).AddDate(0, 0, d) }
	for _, tc := range []struct {
		name string
		w    WindowSpec
	}{
		{"ended", WindowSpec{Type: WindowFixed, First: day(-10), Last: day(-3)}},
		{"not started", WindowSpec{Type: WindowFixed, First: day(3), Last: day(20)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			e.Start, e.AccrueFrom = now.AddDate(0, 0, -10).Truncate(time.Second), now.AddDate(0, 0, -10).Truncate(time.Second)
			store, _ := localTestStore(t)
			seedAccrual(t, store, e)
			m := testManager(t, store, nil)
			big := 1000.0
			_, err := m.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxBudget: &big, Window: &tc.w})
			require.NoError(t, err)
			_, err = m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: &big, Window: &tc.w})
			require.NoError(t, err)
			tick := pinAccrualClock(t, m, now)
			limit := max(windowAccrued(t, m, "p").NetCost/2, 0.000001)
			_, err = m.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxBudget: &limit})
			require.NoError(t, err)
			_, err = m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: &limit})
			require.NoError(t, err)

			tick()
			rep, err := m.RecordDeletion(context.Background(), wholeDeletion("up-a"))
			require.NoError(t, err)
			require.Len(t, rep.Closed, 1)
			b := []Booking{{Project: "p", At: rep.At, Amount: rep.Closed[0].EarlyDeletion}}
			require.Positive(t, b[0].Amount.NetCost)
			tick()
			assert.Empty(t, m.BudgetOverruns(b), "booked at %s, outside the window", rep.At)

			// The same booking in a window that holds it is judged.
			month := WindowSpec{Type: WindowMonthly}
			_, err = m.UpdateProjectBudget("p", BudgetLimitsUpdate{Window: &month})
			require.NoError(t, err)
			tiny := 0.000001
			_, err = m.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxBudget: &tiny})
			require.NoError(t, err)
			got := m.BudgetOverruns(b)
			require.Len(t, got, 1, "the global window still doesn't hold it")
			assert.Equal(t, "p", got[0].Project)

			// And so is it in a lifetime window, which holds every booking.
			life := WindowSpec{Type: WindowLifetime}
			_, err = m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: &tiny, Window: &life})
			require.NoError(t, err)
			got = m.BudgetOverruns(b)
			require.Len(t, got, 2)
			assert.Equal(t, "p", got[0].Project)
			assert.Empty(t, got[1].Project, "the global budget")
		})
	}
}

// TestManager_BudgetOverrunsOnAWindowsLastDay: a booking on a fixed
// window's last day is in it, and judged, as one on the day after isn't
// (#1941 review r4, N2).
func TestManager_BudgetOverrunsOnAWindowsLastDay(t *testing.T) {
	now := time.Now().UTC()
	day := func(d int) time.Time { return utcDay(now).AddDate(0, 0, d) }
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	e.Start, e.AccrueFrom = day(-10), day(-10)
	store, _ := localTestStore(t)
	seedAccrual(t, store, e)
	m := testManager(t, store, nil)
	w := WindowSpec{Type: WindowFixed, First: day(-10), Last: day(-3)}
	big := 1000.0
	_, err := m.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxBudget: &big, Window: &w})
	require.NoError(t, err)
	limit := windowAccrued(t, m, "p").NetCost / 2
	require.Positive(t, limit, "seven days of GLACIER_IR")
	_, err = m.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxBudget: &limit})
	require.NoError(t, err)

	amount := pricelist.NewAmount(1, 1)
	got := m.BudgetOverruns([]Booking{{Project: "p", At: day(-3).Add(23 * time.Hour), Amount: amount}})
	require.Len(t, got, 1, "booked on the window's last day")
	assert.Equal(t, "p", got[0].Project)
	assert.Empty(t, m.BudgetOverruns([]Booking{{Project: "p", At: day(-2), Amount: amount}}), "booked the day after")
}

// TestBudgetWindowStatus_Holds: a window holds a booking on any UTC day from
// its first to its last, both counted; a lifetime window holds every
// booking, and an unknown one, or none, holds none (#1941 review r4, N2).
func TestBudgetWindowStatus_Holds(t *testing.T) {
	at := func(day string, hour int) time.Time {
		d, err := time.Parse(time.DateOnly, day)
		require.NoError(t, err)
		return d.Add(time.Duration(hour) * time.Hour)
	}
	fixed := &BudgetWindowStatus{Type: WindowFixed, Start: "2026-12-01", End: "2026-12-10", EndInclusive: true}
	for _, tt := range []struct {
		name string
		w    *BudgetWindowStatus
		at   time.Time
		want bool
	}{
		{"lifetime", &BudgetWindowStatus{Type: WindowLifetime, Start: "2026-12-01"}, at("2001-01-01", 0), true},
		{"unknown", &BudgetWindowStatus{Type: WindowUnknown, Start: "2026-12-01", End: "2026-12-10"}, at("2026-12-05", 0), false},
		{"none", nil, at("2026-12-05", 0), false},
		{"its first day", fixed, at("2026-12-01", 0), true},
		{"its last day", fixed, at("2026-12-10", 23), true},
		{"the day before", fixed, at("2026-11-30", 23), false},
		{"the day after", fixed, at("2026-12-11", 0), false},
		{"its UTC day", fixed, time.Date(2026, 12, 10, 20, 0, 0, 0, time.FixedZone("UTC-5", -5*3600)), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.w.holds(tt.at))
		})
	}
}

// TestManager_BudgetOverrunsOnNet: a budget is judged on net cost, as
// budgets count it, never on list (#1941 review r3): with contract savings,
// a limit between the window's net and list totals isn't overrun, and a
// booking that takes the net total over a limit the list total was already
// over has crossed it.
func TestManager_BudgetOverrunsOnNet(t *testing.T) {
	start := overrunsAt.AddDate(0, 0, -10)
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	e.Start, e.AccrueFrom = start, start
	require.Less(t, e.Rate.Net, e.Rate.List, "contract savings")
	store, _ := localTestStore(t)
	seedAccrual(t, store, e)
	m := testManager(t, store, nil)
	tick := pinAccrualClock(t, m, overrunsAt)
	require.NoError(t, m.SetProjectBudget("p", 1000, 0, 0, 0))
	before := windowAccrued(t, m, "p")
	tick()
	rep, err := m.RecordDeletion(context.Background(), wholeDeletion("up-a"))
	require.NoError(t, err)
	require.Len(t, rep.Closed, 1)
	b := []Booking{{Project: "p", At: rep.At, Amount: rep.Closed[0].EarlyDeletion}}
	tick()
	after := windowAccrued(t, m, "p")
	require.Less(t, after.NetCost, after.ListCost)

	between := (after.NetCost + after.ListCost) / 2
	require.NoError(t, m.SetProjectBudget("p", between, 0, 0, 0))
	assert.Empty(t, m.BudgetOverruns(b), "under its limit on net, over it on list")

	// Before the booking the window was under the limit on net and over it
	// on list; after it, over on both.
	crossed := (before.NetCost + before.ListCost) / 2
	require.Less(t, crossed, after.NetCost)
	require.NoError(t, m.SetProjectBudget("p", crossed, 0, 0, 0))
	got := m.BudgetOverruns(b)
	require.Len(t, got, 1)
	assert.True(t, got[0].Crossed, "the booking took its net total over")
}
