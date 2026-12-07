package cost

import (
	"encoding/json"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// An entry re-priced by `budget reconcile` (#1883, design B) keeps its one
// Start, so its minimum storage duration counts from there, and accrues
// from each re-pricing on at that re-pricing's rate: its cost is the sum
// over its stretches of bytes × rate × time, and a deletion before the
// minimum ends books the rest of it at the rate in force at the deletion.

// scaledRate is r with every price k times as much, priced from the AWS
// Price List at at.
func scaledRate(r AccrualRate, k float64, at time.Time) AccrualRate {
	r.List, r.Net = k*r.List, k*r.Net
	r.StandardList, r.StandardNet = k*r.StandardList, k*r.StandardNet
	r.MonitoringList, r.MonitoringNet = k*r.MonitoringList, k*r.MonitoringNet
	r.Source, r.PricedAt, r.VerifiedOn = RateLive, at.UTC(), ""
	return r
}

// repricedAt is e re-priced to rate at at, as reconcile re-prices it.
func repricedAt(e AccrualEntry, at time.Time, rate AccrualRate) AccrualEntry {
	e.Repricings = append(slices.Clone(e.Repricings), AccrualRepricing{
		ID: reconcileID("reprice", e.ID, at.UTC().Format(time.RFC3339Nano)), At: at.UTC(), Rate: rate,
	})
	return e
}

// pricedAt is e at rate throughout, with no re-pricing: what e accrues over
// a stretch where rate is in force.
func pricedAt(e AccrualEntry, rate AccrualRate) *AccrualEntry {
	e.Rate, e.Repricings = rate, nil
	return &e
}

// closedBy is e with c added.
func closedBy(e AccrualEntry, c AccrualClose) AccrualEntry {
	e.Closes = append(slices.Clone(e.Closes), c)
	return e
}

// monthAt is a month of bytes as objects objects in e's class at rate.
func monthAt(e AccrualEntry, rate AccrualRate, bytes, objects int64) pricelist.Amount {
	return pricedAt(e, rate).monthly(bytes, objects)
}

// glacierIREntry is a measured GLACIER_IR entry of 10 GiB as 10 objects
// from 10 January 2027, with the class's 90-day minimum (to 10 April).
func glacierIREntry() AccrualEntry {
	e := testEntry("gir", "p", config.StorageClassGlacierIR, 10*gib, 10, day(2027, 1, 10))
	e.StoredBytes, e.MinDays = 10*gib, 90
	return e
}

// G1: TestReprice_SplitsTheCostAtItsTimeAndBooksNoMinimum: a re-price before
// the minimum ends books no early deletion, and the cost splits at its time:
// the old rate before it, the new after, and both over a window spanning it.
func TestReprice_SplitsTheCostAtItsTimeAndBooksNoMinimum(t *testing.T) {
	e := glacierIREntry()
	at := day(2027, 2, 1).Add(12 * time.Hour)
	rate := scaledRate(e.Rate, 1.5, at)
	r := repricedAt(e, at, rate)
	require.NoError(t, r.Validate())
	old, fresh := pricedAt(e, e.Rate), pricedAt(e, rate)
	end := day(2027, 6, 1) // past the minimum's end

	assert.Zero(t, r.earlyDeletionBooked(), "a re-price is no deletion")
	assertSameCost(t, old.Cost(e.Start, at), r.Cost(e.Start, at), "before it")
	assertSameCost(t, AccrualCost{Storage: fresh.Cost(at, end).Storage}, r.Cost(at, end), "after it")
	from, to := day(2027, 1, 20), day(2027, 3, 1)
	want := old.Cost(from, at).Storage.Plus(fresh.Cost(at, to).Storage)
	got := r.Cost(from, to)
	assertAmount(t, want.ListCost, want.NetCost, got.Storage, "spanning it")
	assert.Zero(t, got.EarlyDeletion)
	_, closed := r.ClosedAt()
	assert.False(t, closed)
	bytes, objects, open := r.openSize()
	assert.Equal(t, []any{10 * gib, int64(10), true}, []any{bytes, objects, open}, "a re-price closes nothing")
}

// G2: TestReprice_ThenADeletionBooksTheMinimumOnceAtTheNewRate: a deletion
// after a re-price, before the minimum ends, books the rest of the minimum
// from its start, once, at the rate in force at the deletion.
func TestReprice_ThenADeletionBooksTheMinimumOnceAtTheNewRate(t *testing.T) {
	e := glacierIREntry()
	at, deleted, minEnd := day(2027, 2, 1), day(2027, 3, 1), day(2027, 4, 10)
	rate := scaledRate(e.Rate, 1.5, at)
	r := closedBy(repricedAt(e, at, rate), AccrualClose{ID: "del", At: deleted, Whole: true, Reason: CloseDelete})
	require.NoError(t, r.Validate())

	early := monthAt(e, rate, 10*gib, 10).Times(storageMonths(deleted, minEnd))
	assertAmount(t, early.ListCost, early.NetCost, r.earlyDeletionBooked(), "the rest of the minimum, once")
	assertAmount(t, early.ListCost, early.NetCost, r.Cost(deleted, deleted.Add(time.Second)).EarlyDeletion, "booked at the deletion")
	whole := r.Cost(e.Start, day(2027, 12, 1))
	storage := pricedAt(e, e.Rate).Cost(e.Start, at).Storage.Plus(pricedAt(e, rate).Cost(at, deleted).Storage)
	assertAmount(t, storage.ListCost, storage.NetCost, whole.Storage, "old to the re-price, new to the deletion")
	assertAmount(t, early.ListCost, early.NetCost, whole.EarlyDeletion, "no other charge")
}

// G3: TestReprice_AfterTheMinimumBooksNoEarlyDeletion: a re-price after the
// minimum ends, and a deletion after it, book no early deletion anywhere;
// what is stored after the re-price accrues at its rate.
func TestReprice_AfterTheMinimumBooksNoEarlyDeletion(t *testing.T) {
	e := testEntry("ia", "p", config.StorageClassStandardIA, 10*gib, 10, day(2027, 1, 10))
	e.StoredBytes, e.MinDays = 10*gib, 30 // to 9 February
	at, deleted := day(2027, 3, 1), day(2027, 3, 15)
	rate := scaledRate(e.Rate, 2, at)
	r := closedBy(repricedAt(e, at, rate), AccrualClose{ID: "del", At: deleted, Whole: true, Reason: CloseDelete})
	require.NoError(t, r.Validate())
	assert.Zero(t, r.earlyDeletionBooked())
	got := r.Cost(at, day(2027, 6, 1))
	want := pricedAt(e, rate).Cost(at, deleted).Storage
	assertAmount(t, want.ListCost, want.NetCost, got.Storage, "at the new rate to the deletion")
	assert.Zero(t, got.EarlyDeletion)
}

// G4: TestReprice_TwiceKeepsTheMinimumFromTheStart: two re-prices in a row,
// then a deletion before the minimum ends: the minimum spans both rate
// changes, and still counts from the entry's start. Each stretch of it is
// at the rate in force over it, and its rest at the deletion's.
func TestReprice_TwiceKeepsTheMinimumFromTheStart(t *testing.T) {
	e := glacierIREntry()
	first, second, deleted, minEnd := day(2027, 2, 1), day(2027, 3, 1), day(2027, 3, 15), day(2027, 4, 10)
	r1, r2 := scaledRate(e.Rate, 1.5, first), scaledRate(e.Rate, 2, second)
	r := closedBy(repricedAt(repricedAt(e, first, r1), second, r2),
		AccrualClose{ID: "del", At: deleted, Whole: true, Reason: CloseDelete})
	require.NoError(t, r.Validate())

	early := monthAt(e, r2, 10*gib, 10).Times(storageMonths(deleted, minEnd))
	assertAmount(t, early.ListCost, early.NetCost, r.earlyDeletionBooked(), "from the entry's start, at the second rate")
	whole := r.Cost(e.Start, day(2028, 1, 1))
	storage := pricedAt(e, e.Rate).Cost(e.Start, first).Storage.
		Plus(pricedAt(e, r1).Cost(first, second).Storage).
		Plus(pricedAt(e, r2).Cost(second, deleted).Storage)
	assertAmount(t, storage.ListCost, storage.NetCost, whole.Storage, "each stretch at its rate")
	minimum := storage.Plus(early)
	got := whole.Storage.Plus(whole.EarlyDeletion)
	assertAmount(t, minimum.ListCost, minimum.NetCost, got, "the minimum, charged once")
}

// G6: TestReprice_CarriesWhatIsOpenAndAClosesInsideAStretch: a prune before
// a re-price leaves what the re-price carries on; a prune inside a
// re-priced stretch books its early deletion at that stretch's rate; and a
// later re-price prices what that prune left.
func TestReprice_CarriesWhatIsOpenAndAClosesInsideAStretch(t *testing.T) {
	e := glacierIREntry()
	pruned, first, inside, second, minEnd := day(2027, 1, 20), day(2027, 2, 1), day(2027, 2, 15), day(2027, 3, 1), day(2027, 4, 10)
	r1, r2 := scaledRate(e.Rate, 1.5, first), scaledRate(e.Rate, 2, second)
	r := closedBy(e, AccrualClose{ID: "prune-1", At: pruned, StoredBytes: 4 * gib, Objects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6, Reason: ClosePrune})
	r = repricedAt(r, first, r1)
	r = closedBy(r, AccrualClose{ID: "prune-2", At: inside, StoredBytes: 2 * gib, Objects: 2, RemainingBytes: 4 * gib, RemainingObjects: 4, Reason: ClosePrune})
	r = repricedAt(r, second, r2)
	require.NoError(t, r.Validate())

	early := monthAt(e, e.Rate, 4*gib, 4).Times(storageMonths(pruned, minEnd)).
		Plus(monthAt(e, r1, 2*gib, 2).Times(storageMonths(inside, minEnd)))
	assertAmount(t, early.ListCost, early.NetCost, r.earlyDeletionBooked(), "each prune at the rate in force at it")
	end := day(2027, 5, 1)
	storage := monthAt(e, e.Rate, 10*gib, 10).Times(storageMonths(e.Start, pruned)).
		Plus(monthAt(e, e.Rate, 6*gib, 6).Times(storageMonths(pruned, first))).
		Plus(monthAt(e, r1, 6*gib, 6).Times(storageMonths(first, inside))).
		Plus(monthAt(e, r1, 4*gib, 4).Times(storageMonths(inside, second))).
		Plus(monthAt(e, r2, 4*gib, 4).Times(storageMonths(second, end)))
	got := r.Cost(e.Start, end)
	assertAmount(t, storage.ListCost, storage.NetCost, got.Storage, "bytes × rate × time over each stretch")
	bytes, objects, _ := r.openSize()
	assert.Equal(t, []int64{4 * gib, 4}, []int64{bytes, objects})
}

// G7: TestReprice_SettlingChangesNoWindowsTotal: settling a ledger past a
// re-price, at a boundary within a day, changes no window's total, which
// splits at the re-price; and a deletion after the settlement books its
// early deletion once, at the new rate, settled again or not.
func TestReprice_SettlingChangesNoWindowsTotal(t *testing.T) {
	e := glacierIREntry()
	at := day(2027, 2, 1).Add(12 * time.Hour)
	rate := scaledRate(e.Rate, 1.5, at)
	l := AccrualLedger{Entries: []AccrualEntry{repricedAt(e, at, rate)}}
	windows := [][2]time.Time{
		{day(2027, 1, 1), day(2027, 2, 1)}, {day(2027, 2, 1), day(2027, 3, 1)},
		{day(2027, 3, 1), day(2027, 4, 1)}, {day(2027, 1, 1), day(2028, 1, 1)},
	}
	feb := pricedAt(e, e.Rate).Cost(day(2027, 2, 1), at).Storage.Plus(pricedAt(e, rate).Cost(at, day(2027, 3, 1)).Storage)
	assertAmount(t, feb.ListCost, feb.NetCost, l.ProjectCost("p", windows[1][0], windows[1][1]).Storage, "February splits at the re-price")

	settled, err := l.Settle(day(2027, 2, 10), day(2027, 2, 10))
	require.NoError(t, err)
	for _, w := range windows {
		assertSameCost(t, l.ProjectCost("p", w[0], w[1]), settled.ProjectCost("p", w[0], w[1]), w[0].Format(time.DateOnly))
	}

	deleted, minEnd := day(2027, 2, 20), day(2027, 4, 10)
	del := AccrualClose{ID: "del", At: deleted, Whole: true, Reason: CloseDelete}
	unsettled := AccrualLedger{Entries: []AccrualEntry{closedBy(l.Entries[0], del)}}
	settled.Entries[0] = closedBy(settled.Entries[0], del)
	again, err := settled.Settle(day(2027, 3, 1), day(2027, 3, 1))
	require.NoError(t, err)
	early := monthAt(e, rate, 10*gib, 10).Times(storageMonths(deleted, minEnd))
	for name, got := range map[string]AccrualLedger{"unsettled": unsettled, "settled before it": settled, "settled after it": again} {
		total := got.ProjectCost("p", day(2027, 1, 1), day(2028, 1, 1))
		assertAmount(t, early.ListCost, early.NetCost, total.EarlyDeletion, name+": once, at the new rate")
		assertSameCost(t, unsettled.ProjectCost("p", day(2027, 1, 1), day(2028, 1, 1)), total, name)
	}
}

// G8 (the entry's half): TestMergeEntry_MergesRepricingsAsASet: two
// writers' copies of an entry merge their re-pricings as a set, by ID,
// either way round, in the order of their times; copies of one that differ
// are refused; one at or after the entry's whole close is dropped, since it
// prices nothing; and the field round-trips through JSON, and is left out
// of an entry with none.
func TestMergeEntry_MergesRepricingsAsASet(t *testing.T) {
	e := glacierIREntry()
	first, second := day(2027, 2, 1), day(2027, 3, 1)
	r1, r2 := scaledRate(e.Rate, 1.5, first), scaledRate(e.Rate, 2, second)
	one := repricedAt(e, first, r1)
	both := repricedAt(one, second, r2)
	for name, pair := range map[string][2]AccrualEntry{"fresh has one": {one, both}, "fresh has both": {both, one}} {
		t.Run(name, func(t *testing.T) {
			got, err := mergeEntry(pair[0], pair[1])
			require.NoError(t, err)
			assert.Equal(t, both.Repricings, got.Repricings)
			require.NoError(t, got.Validate())
		})
	}

	differs := one
	differs.Repricings = slices.Clone(one.Repricings)
	differs.Repricings[0].Rate.Net *= 1.01
	_, err := mergeEntry(one, differs)
	require.Error(t, err, "two copies of one re-pricing that differ")
	assert.Contains(t, err.Error(), one.Repricings[0].ID)

	deleted := closedBy(e, AccrualClose{ID: "del", At: day(2027, 2, 20), Whole: true, Reason: CloseDelete})
	got, err := mergeEntry(deleted, both)
	require.NoError(t, err)
	assert.Equal(t, one.Repricings, got.Repricings, "the re-pricing after the whole close is dropped")
	require.NoError(t, got.Validate())

	raw, err := json.Marshal(both)
	require.NoError(t, err)
	var back AccrualEntry
	require.NoError(t, json.Unmarshal(raw, &back))
	assert.Equal(t, both.Repricings[1].Rate, back.Repricings[1].Rate)
	raw, err = json.Marshal(e)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "repricings", "an entry with none has no field")
}

// G14: TestAccrualEntry_ValidateRefusesABadRepricing: a re-pricing must
// have an ID and a time after the entry's start, come after the one before
// it, be before the entry's whole close, and be priced from the Price List
// or an override, at a rate that is a price; and only an entry recorded,
// adopted for good or opened by reconcile has any.
func TestAccrualEntry_ValidateRefusesABadRepricing(t *testing.T) {
	e := glacierIREntry()
	first, second := day(2027, 2, 1), day(2027, 3, 1)
	good := repricedAt(repricedAt(e, first, scaledRate(e.Rate, 1.5, first)), second, scaledRate(e.Rate, 2, second))
	require.NoError(t, good.Validate())
	edit := func(f func(*AccrualEntry)) AccrualEntry {
		x := good
		x.Repricings = slices.Clone(good.Repricings)
		f(&x)
		return x
	}
	for name, tc := range map[string]struct {
		e    AccrualEntry
		want string
	}{
		"no id":           {edit(func(x *AccrualEntry) { x.Repricings[0].ID = "" }), "no id"},
		"no time":         {edit(func(x *AccrualEntry) { x.Repricings[0].At = time.Time{} }), "no time"},
		"at the start":    {edit(func(x *AccrualEntry) { x.Repricings[0].At = e.Start }), "after the entry's start"},
		"before it":       {edit(func(x *AccrualEntry) { x.Repricings[0].At = e.Start.Add(-time.Hour) }), "after the entry's start"},
		"one instant":     {edit(func(x *AccrualEntry) { x.Repricings[1].At = first }), "after the one before it"},
		"out of order":    {edit(func(x *AccrualEntry) { x.Repricings[0], x.Repricings[1] = x.Repricings[1], x.Repricings[0] }), "after the one before it"},
		"one id twice":    {edit(func(x *AccrualEntry) { x.Repricings[1].ID = x.Repricings[0].ID }), "twice"},
		"from the table":  {edit(func(x *AccrualEntry) { x.Repricings[1].Rate.Source = RateTable }), "Price List or a price override"},
		"highest":         {edit(func(x *AccrualEntry) { x.Repricings[1].Rate.Source = RateHighest }), "Price List or a price override"},
		"regional":        {edit(func(x *AccrualEntry) { x.Repricings[1].Rate.Source = RateRegional }), "Price List or a price override"},
		"no source":       {edit(func(x *AccrualEntry) { x.Repricings[1].Rate.Source = "" }), "Price List or a price override"},
		"not a price":     {edit(func(x *AccrualEntry) { x.Repricings[1].Rate.Net = math.NaN() }), "isn't a price"},
		"free":            {edit(func(x *AccrualEntry) { x.Repricings[1].Rate.List = 0 }), "no storage rate"},
		"after the close": {closedBy(good, AccrualClose{ID: "del", At: day(2027, 2, 15), Whole: true, Reason: CloseDelete}), "after the entry was closed"},
		"at the close":    {closedBy(good, AccrualClose{ID: "del", At: second, Whole: true, Reason: CloseDelete}), "after the entry was closed"},
		"provisional": {edit(func(x *AccrualEntry) {
			x.Origin, x.Provisional = AccrualAdopted, &AccrualProvisional{}
		}), "provisional"},
		"carried": {edit(func(x *AccrualEntry) { x.Origin, x.UploadID = AccrualCarried, CarriedForwardKey }), "carried"},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.e.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	custom := edit(func(x *AccrualEntry) { x.Repricings[1].Rate.Source = RateCustom })
	assert.NoError(t, custom.Validate(), "an override's price")
	partly := closedBy(e, AccrualClose{ID: "prune", At: day(2027, 1, 20), StoredBytes: gib, Objects: 1, RemainingBytes: 9 * gib, RemainingObjects: 9, Reason: ClosePrune})
	partly = repricedAt(partly, first, scaledRate(e.Rate, 1.5, first))
	assert.NoError(t, partly.Validate(), "a re-pricing after a partial close prices what it left")
}

// TestRepricedDetail: a re-pricing says what priced it otherwise.
func TestRepricedDetail(t *testing.T) {
	with := func(r AccrualRate, f func(*AccrualRate)) AccrualRate { f(&r); return r }
	live := AccrualRate{List: 0.004, Net: 0.004, StandardList: 0.023, StandardNet: 0.023, Source: RateLive}
	table := with(live, func(r *AccrualRate) { r.Source = RateTable })
	custom := func(net float64) AccrualRate {
		return with(live, func(r *AccrualRate) { r.Net, r.Source = net, RateCustom })
	}
	for name, tc := range map[string]struct {
		from, to AccrualRate
		says     string
	}{
		"an override, from the table":  {table, custom(0.003), "a price override prices it now"},
		"an override, from the list":   {live, custom(0.003), "a price override prices it now"},
		"no override now":              {custom(0.003), live, "no price override applies to it now, and the AWS Price List prices it"},
		"a discount":                   {live, with(live, func(r *AccrualRate) { r.Net = 0.0036 }), "its net price changed with the contract pricing"},
		"an override's rate":           {custom(0.003), custom(0.002), "its net price changed with the contract pricing"},
		"a hair off, and a discount":   {live, with(live, func(r *AccrualRate) { r.List, r.Net = 0.004*(1+1e-12), 0.0036 }), "its net price changed with the contract pricing"},
		"the Price List's":             {live, with(live, func(r *AccrualRate) { r.List, r.Net = 0.005, 0.005 }), "the AWS Price List prices it otherwise"},
		"STANDARD's, for its overhead": {live, with(live, func(r *AccrualRate) { r.StandardList, r.StandardNet = 0.03, 0.03 }), "the AWS Price List prices it otherwise"},
		"the list beside an override":  {custom(0.003), with(custom(0.003), func(r *AccrualRate) { r.List = 0.005 }), "the AWS Price List prices it otherwise"},
		"the monitoring fee":           {live, with(live, func(r *AccrualRate) { r.MonitoringList, r.MonitoringNet = 0.003, 0.003 }), "Intelligent-Tiering's monitoring fee changed"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.says+"; it accrues at it from the snapshot on", repricedDetail(&tc.from, &tc.to))
		})
	}
}

// TestAccrualLedger_CopiesShareNoRepricing: a ledger's copy (clone, for a
// reconcile's plan) and its settled form share no re-pricing with it, so a
// change to one changes nothing in the other.
func TestAccrualLedger_CopiesShareNoRepricing(t *testing.T) {
	e := glacierIREntry()
	at := day(2027, 2, 1).Add(12 * time.Hour)
	rate := scaledRate(e.Rate, 1.5, at)
	l := AccrualLedger{Entries: []AccrualEntry{repricedAt(e, at, rate)}}
	settled, err := l.Settle(day(2027, 2, 10), day(2027, 2, 10))
	require.NoError(t, err)
	for name, c := range map[string]AccrualLedger{"clone": l.clone(), "settled": settled} {
		require.Len(t, c.Entries, 1, name)
		require.Len(t, c.Entries[0].Repricings, 1, name)
		c.Entries[0].Repricings[0].Rate.List = 99
		assert.Equal(t, rate.List, l.Entries[0].Repricings[0].Rate.List, name)
	}
}
