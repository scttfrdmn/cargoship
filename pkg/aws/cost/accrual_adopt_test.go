package cost

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// legacyRecord is an upload record as every release writes it: no stored
// size, no operation id. Its cost is below what the table prices it at, so
// it is adopted at the table's prices (adoptedEntry's floor doesn't apply).
func legacyRecord(job, project, class string, size int64, at time.Time) CostRecord {
	return CostRecord{
		Timestamp: at, Operation: "upload", Service: "s3", Region: "us-east-1", StorageClass: class,
		SizeBytes: size, SizeGB: float64(size) / float64(gib), Cost: 0.0001, OriginalCost: 0.0001, Currency: "USD",
		FileName: job, JobID: job, ProjectID: project,
	}
}

// entriesByID is l's entries by id, failing t on an id twice.
func entriesByID(t *testing.T, l AccrualLedger) map[string]AccrualEntry {
	t.Helper()
	m := map[string]AccrualEntry{}
	for _, e := range l.Entries {
		_, dup := m[e.ID]
		require.False(t, dup, "entry %s is in the ledger twice", e.ID)
		m[e.ID] = e
	}
	return m
}

var adoptNow = day(2027, 6, 10)

// recordedAt2446 is when a test that checks a record's first month
// (firstMonthList) dates the record (#2446). Adoption floors an entry's
// first month at what its record cost (firstMonth), and firstMonthList
// measures what the entry accrues from its start to a calendar month on,
// which is that month only where the two calendar months it spans are as
// long: here December's 31 days, then January's. Dated by the wall clock, a
// record made in January or later, or in the hour before December, accrued
// more or less in that span than the month it was floored at, and the
// tests failed.
var recordedAt2446 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// TestAdoptLegacy_EachRecordOnce: every legacy record with no entry is
// adopted, once, at the table's rate for its class, erring high for a class
// the table doesn't price; a record with an entry, or one its digest
// dropped, isn't adopted again (#1444 §2.4).
func TestAdoptLegacy_EachRecordOnce(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	std := legacyRecord("j1", "p", "STANDARD", 10*gib, day(2027, 1, 3))
	none := legacyRecord("j2", "p", "", gib, day(2027, 1, 4))
	rrs := legacyRecord("j3", "p", "reduced-redundancy", gib, day(2027, 1, 5))
	odd := legacyRecord("j4", "q", "OUTPOSTS", gib, day(2027, 1, 6))
	deep := legacyRecord("j5", "q", "DEEP_ARCHIVE", 3*gib, day(2027, 1, 7))
	written := legacyRecord("j6", "p", "STANDARD", gib, day(2027, 1, 8))
	gone := legacyRecord("j7", "p", "STANDARD", gib, day(2027, 1, 9))

	own := testEntry(AccrualID(written), "p", config.StorageClassStandard, gib, 1, day(2027, 1, 8))
	l := AccrualLedger{
		Entries: []AccrualEntry{own},
		Digests: map[string]AccrualDigest{"p": {
			SettledThrough: day(2027, 5, 1),
			Dropped:        []AccrualDropped{{ID: AccrualID(gone), Origin: AccrualAdopted, RawBytes: gib, Start: gone.Timestamp}},
		}},
	}
	legacy := LedgerState{Records: []CostRecord{std, none, rrs, odd, deep, written, gone}}
	got, skipped := adoptLegacy(l, legacy, p, adoptNow)
	require.Empty(t, skipped)
	require.NoError(t, got.Validate())

	byID := entriesByID(t, got)
	require.Len(t, byID, 6, "five adopted, the written one kept, the dropped one not adopted again")
	assert.Equal(t, own, byID[AccrualID(written)], "an entry it has is left as it is")
	assert.NotContains(t, byID, AccrualID(gone))

	tests := []struct {
		r      CostRecord
		class  config.StorageClass
		list   float64
		source string
	}{
		{std, config.StorageClassStandard, pricingfallback.StoragePrice(config.StorageClassStandard), RateTable},
		{none, config.StorageClassStandard, pricingfallback.StoragePrice(config.StorageClassStandard), RateTable},
		{rrs, config.StorageClassStandard, 0.024, RateTable},
		{odd, config.StorageClassStandard, 0.11, RateHighest},
		{deep, config.StorageClassDeepArchive, pricingfallback.StoragePrice(config.StorageClassDeepArchive), RateTable},
	}
	for _, tt := range tests {
		e := byID[AccrualID(tt.r)]
		assert.Equal(t, AccrualAdopted, e.Origin, tt.r.JobID)
		assert.Equal(t, tt.class, e.Class, tt.r.JobID)
		assert.InDelta(t, tt.list, e.Rate.List, 1e-12, "%s: the table's price for the record's class, through StoragePriceErringHigh", tt.r.JobID)
		assert.Equal(t, tt.source, e.Rate.Source, tt.r.JobID)
		assert.Equal(t, pricingfallback.VerifiedOn, e.Rate.VerifiedOn, tt.r.JobID)
		assert.Equal(t, adoptNow, e.Rate.PricedAt, tt.r.JobID)
		assert.Zero(t, e.Objects, "%s: the object count isn't known", tt.r.JobID)
		assert.Equal(t, tt.r.SizeBytes, e.RawBytes, tt.r.JobID)
		assert.Equal(t, tt.r.Timestamp.UTC(), e.Start, "%s: it accrues from the record's time (P4)", tt.r.JobID)
		assert.Empty(t, e.Location, tt.r.JobID)
		assert.Positive(t, e.OneTime.ListCost, "%s: its requests", tt.r.JobID)
	}
	assert.Equal(t, "reduced-redundancy", byID[AccrualID(rrs)].RecordedClass)
	assert.Equal(t, "OUTPOSTS", byID[AccrualID(odd)].RecordedClass)
	assert.InDelta(t, pricingfallback.StoragePrice(config.StorageClassStandard), byID[AccrualID(deep)].Rate.StandardList, 1e-12, "DEEP_ARCHIVE's 8 KB an object at STANDARD's")

	again, _ := adoptLegacy(got, legacy, p, adoptNow.Add(time.Hour))
	assert.Equal(t, got, again, "adopting again adopts nothing")
}

// TestAdoptLegacy_UnderAContract: an adopted entry's net is the table's
// price under the user's contract pricing, and its list the table's.
func TestAdoptLegacy_UnderAContract(t *testing.T) {
	contract := pricelist.NewContract(&config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 10}}})
	r := legacyRecord("j1", "p", "GLACIER_IR", 10*gib, day(2027, 1, 3))
	got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{r}}, accrualPricer{contract: contract}, adoptNow)
	require.Len(t, got.Entries, 1)
	e := got.Entries[0]
	list := pricingfallback.StoragePrice(config.StorageClassGlacierIR)
	assert.InDelta(t, list, e.Rate.List, 1e-12)
	assert.InDelta(t, 0.9*list, e.Rate.Net, 1e-12)
	assert.Equal(t, []string{"EDP"}, e.Rate.Discounts)
	assert.InDelta(t, 0.9*e.OneTime.ListCost, e.OneTime.NetCost, 1e-12, "the requests too")
}

// TestAdoptLegacy_CarriedTotals: the records a trim folded into carried
// totals become one carried entry at the first save (§2.4), erring high:
// STANDARD, on their raw bytes, from the first of them, and the digest keeps
// the totals as adoption saw them. Of the records trimmed later, one that
// had an entry is marked as carried, its entry standing for it; one no entry
// stood for (the pathological old-only stretch) gets another carried entry.
func TestAdoptLegacy_CarriedTotals(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	first, last := day(2026, 3, 1), day(2026, 9, 1)
	legacy := LedgerState{Carried: map[string]CarriedTotals{"p": {Records: 5, SizeBytes: 50 * gib, First: first, Last: last}}}

	migrated, _ := adoptLegacy(AccrualLedger{}, legacy, p, adoptNow)
	require.NoError(t, migrated.Validate())
	require.Len(t, migrated.Entries, 1)
	c := migrated.Entries[0]
	assert.Equal(t, AccrualCarried, c.Origin)
	assert.Equal(t, config.StorageClassStandard, c.Class)
	assert.Equal(t, 50*gib, c.RawBytes)
	assert.EqualValues(t, 5, c.Objects, "a record is an object at least")
	assert.Equal(t, first, c.Start)
	assert.Equal(t, CarriedForwardKey, c.UploadID)
	assert.Equal(t, AccrualSeen{Records: 5, Bytes: 50 * gib, First: first, Last: last}, migrated.Digests["p"].Carried,
		"the totals as adoption saw them, with the entry, in one object")

	again, _ := adoptLegacy(migrated, legacy, p, adoptNow.Add(time.Hour))
	assert.Equal(t, migrated, again, "the carried records are covered: nothing more")

	// Two more records were trimmed since: one this build adopted (its entry
	// stands for it), one no binary of this version saw.
	seen := legacyRecord("seen", "p", "STANDARD", 2*gib, day(2026, 10, 1))
	withSeen, _ := adoptLegacy(migrated, LedgerState{Records: []CostRecord{seen}, Carried: legacy.Carried}, p, adoptNow)
	trimmed := CarriedTotals{Records: 7, SizeBytes: 50*gib + 2*gib + 3*gib, First: first, Last: day(2026, 11, 1)}
	got, _ := adoptLegacy(withSeen, LedgerState{Carried: map[string]CarriedTotals{"p": trimmed}}, p, adoptNow)
	require.NoError(t, got.Validate())
	byID := entriesByID(t, got)
	require.Len(t, byID, 3, "the migration's carried entry, the seen record's, and one for the unseen")
	assert.Equal(t, AccrualLeftCarried, byID[AccrualID(seen)].Left, "the seen record's entry stands for it, carried")
	var residual []AccrualEntry
	for _, e := range got.Entries {
		if e.Origin == AccrualCarried && e.ID != c.ID {
			residual = append(residual, e)
		}
	}
	require.Len(t, residual, 1)
	assert.Equal(t, 3*gib, residual[0].RawBytes, "the unseen record's bytes: the bytes carried since, less the seen record's")
	assert.EqualValues(t, 1, residual[0].Objects)
	assert.Equal(t, seenOf(trimmed), got.Digests["p"].Carried)
	assert.Equal(t, 55*gib, representedBytes(got, "p"), "every carried record once")

	stable, _ := adoptLegacy(got, LedgerState{Carried: map[string]CarriedTotals{"p": trimmed}}, p, adoptNow)
	assert.Equal(t, got, stable)
}

// TestAdoptLegacy_TheTrimmedBoundary: a record whose entry's start is the
// carried totals' first or last record's time (one record trimmed: both) is
// one they carry, its entry standing for it, so no carried entry counts it
// again.
func TestAdoptLegacy_TheTrimmedBoundary(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	c := CarriedTotals{Records: 2, SizeBytes: 3 * gib, First: day(2026, 3, 1), Last: day(2026, 3, 9)}
	for name, at := range map[string]time.Time{"first": c.First, "last": c.Last} {
		t.Run(name, func(t *testing.T) {
			r := legacyRecord("r", "p", "STANDARD", 2*gib, at)
			withR, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{r}}, p, adoptNow)
			got, _ := adoptLegacy(withR, LedgerState{Carried: map[string]CarriedTotals{"p": c}}, p, adoptNow)
			require.NoError(t, got.Validate())
			assert.Equal(t, AccrualLeftCarried, entriesByID(t, got)[AccrualID(r)].Left)
			assert.Equal(t, 3*gib, representedBytes(got, "p"), "r once, and the other record by a carried entry")
		})
	}
	t.Run("one record", func(t *testing.T) {
		r := legacyRecord("r", "p", "STANDARD", 2*gib, day(2026, 3, 1))
		withR, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{r}}, p, adoptNow)
		c := CarriedTotals{Records: 1, SizeBytes: 2 * gib, First: r.Timestamp, Last: r.Timestamp}
		got, _ := adoptLegacy(withR, LedgerState{Carried: map[string]CarriedTotals{"p": c}}, p, adoptNow)
		require.Len(t, got.Entries, 1, "no carried entry")
		assert.Equal(t, AccrualLeftCarried, got.Entries[0].Left)
	})
}

// TestAdoptLegacy_CarriedEntriesDiffer: two trims that each carry one record
// no entry stands for, of the same size, give two carried entries, whose ids
// differ: the totals they were made between do.
func TestAdoptLegacy_CarriedEntriesDiffer(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	one := CarriedTotals{Records: 1, SizeBytes: gib, First: day(2026, 3, 1), Last: day(2026, 3, 1)}
	two := CarriedTotals{Records: 2, SizeBytes: 2 * gib, First: day(2026, 3, 1), Last: day(2026, 3, 2)}
	got := adoptSteps(AccrualLedger{}, p, LedgerState{Carried: map[string]CarriedTotals{"p": one}}, LedgerState{Carried: map[string]CarriedTotals{"p": two}})
	require.NoError(t, got.Validate(), "each id once")
	require.Len(t, entriesByID(t, got), 2)
	assert.Equal(t, 2*gib, representedBytes(got, "p"))
}

// TestAdoptLegacy_CarriedSizeGB: carried totals with no byte count (folded
// from records that have only SizeGB) are carried on their SizeGB.
func TestAdoptLegacy_CarriedSizeGB(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	c := CarriedTotals{Records: 2, SizeGB: 5, First: day(2026, 3, 1), Last: day(2026, 3, 2)}
	got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Carried: map[string]CarriedTotals{"p": c}}, p, adoptNow)
	require.Len(t, got.Entries, 1)
	assert.Equal(t, 5*gib, got.Entries[0].RawBytes)
}

// TestAdoptLegacy_EachRecordOnceOnly: a record the legacy ledger holds twice
// is adopted once, and one adoption can't price (a hand edit's negative
// size) isn't adopted: its id is returned.
func TestAdoptLegacy_EachRecordOnceOnly(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	r := legacyRecord("r", "p", "STANDARD", gib, day(2027, 1, 3))
	bad := legacyRecord("bad", "p", "STANDARD", -1, day(2027, 1, 4))
	got, skipped := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{r, r, bad}}, p, adoptNow)
	require.NoError(t, got.Validate())
	require.Len(t, got.Entries, 1)
	assert.Equal(t, AccrualID(r), got.Entries[0].ID)
	assert.Equal(t, []string{AccrualID(bad)}, skipped)
}

// TestAdoptLegacy_PrunesTrimmedDropped: a dropped entry's id is kept only
// while its record is in the legacy ledger, where it stops the record being
// adopted again. Once the record has left, the id is pruned, and a record
// the carried totals carry that it stood for is counted with them, so no
// carried entry counts it again.
func TestAdoptLegacy_PrunesTrimmedDropped(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	old := legacyRecord("old", "p", "STANDARD", 4*gib, day(2026, 1, 5))
	kept := legacyRecord("kept", "p", "STANDARD", gib, day(2026, 1, 6))
	later := legacyRecord("later", "p", "STANDARD", gib, day(2026, 8, 6))
	digest := AccrualDigest{
		SettledThrough: day(2026, 5, 1),
		Dropped: []AccrualDropped{
			{ID: AccrualID(old), Origin: AccrualAdopted, RawBytes: 4 * gib, Start: old.Timestamp},
			{ID: AccrualID(kept), Origin: AccrualFromRecord, RawBytes: gib, Start: kept.Timestamp},
			{ID: AccrualID(later), Origin: AccrualFromRecord, RawBytes: gib, Start: later.Timestamp},
			{ID: "reconciled", Origin: AccrualReconciled, RawBytes: gib, Start: day(2026, 1, 1)},
		},
	}
	for i := 1; i < len(digest.Dropped); i++ { // sorted by id, as Settle keeps them
		for j := i; j > 0 && digest.Dropped[j].ID < digest.Dropped[j-1].ID; j-- {
			digest.Dropped[j], digest.Dropped[j-1] = digest.Dropped[j-1], digest.Dropped[j]
		}
	}
	l := AccrualLedger{Digests: map[string]AccrualDigest{"p": digest}}
	require.NoError(t, l.Validate())
	legacy := LedgerState{
		Records: []CostRecord{kept},
		// old was trimmed into the carried totals; later left uncarried.
		Carried: map[string]CarriedTotals{"p": {Records: 1, SizeBytes: 4 * gib, First: old.Timestamp, Last: day(2026, 2, 1)}},
	}
	got, _ := adoptLegacy(l, legacy, p, adoptNow)
	require.NoError(t, got.Validate())
	d := got.Digests["p"]
	var ids []string
	for _, x := range d.Dropped {
		ids = append(ids, x.ID)
	}
	assert.ElementsMatch(t, []string{AccrualID(kept), "reconciled"}, ids,
		"the ids of the records that left are pruned; one of a record still there, or with no legacy record, never is")
	assert.Equal(t, seenOf(legacy.Carried["p"]), d.Carried)
	assert.Empty(t, got.Entries, "the trimmed record is covered: no carried entry, and nothing adopted again")

	again, _ := adoptLegacy(got, legacy, p, adoptNow)
	assert.Equal(t, got, again)
}

// representedBytes is the raw bytes l's entries of project stand for.
func representedBytes(l AccrualLedger, project string) int64 {
	var n int64
	for _, e := range l.Entries {
		if e.Project == project {
			n += e.RawBytes
		}
	}
	return n
}

// adoptSteps adopts each of steps into l in turn, as successive saves do.
func adoptSteps(l AccrualLedger, p accrualPricer, steps ...LedgerState) AccrualLedger {
	for _, s := range steps {
		l, _ = adoptLegacy(l, s, p, adoptNow)
	}
	return l
}

// TestAdoptLegacy_AWipeOfTheCarriedTotals: a release before v0.47.0 drops
// the carried totals when it saves, and a later trim starts them again from
// nothing. The records the new totals carry are new ones, and a record no
// entry stands for among them gets one, whether or not a save saw the totals
// wiped (the #1768 review: 50 GiB against 53).
func TestAdoptLegacy_AWipeOfTheCarriedTotals(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	migrated, _ := adoptLegacy(AccrualLedger{}, LedgerState{Carried: map[string]CarriedTotals{
		"p": {Records: 5, SizeBytes: 50 * gib, First: day(2026, 1, 1), Last: day(2026, 2, 1)},
	}}, p, adoptNow)
	require.Equal(t, 50*gib, representedBytes(migrated, "p"))
	retrimmed := LedgerState{Carried: map[string]CarriedTotals{
		"p": {Records: 1, SizeBytes: 3 * gib, First: day(2026, 3, 1), Last: day(2026, 3, 1)},
	}}
	for name, steps := range map[string][]LedgerState{
		"the wipe seen":     {{}, retrimmed},
		"the wipe not seen": {retrimmed},
	} {
		t.Run(name, func(t *testing.T) {
			got := adoptSteps(migrated, p, steps...)
			require.NoError(t, got.Validate())
			assert.Equal(t, 53*gib, representedBytes(got, "p"))
			assert.Equal(t, got, adoptSteps(got, p, retrimmed), "adopting again adopts nothing")
		})
	}
}

// TestAdoptLegacy_ARecordDroppedUncarried: a release before v0.47.0 trims
// by dropping records, carrying nothing. A record it drops that has an entry
// isn't one a later trim's carried totals count, though it is older than
// their newest: the record they do count, which no entry stands for, gets
// one (the #1768 review: 2 GiB against 6).
func TestAdoptLegacy_ARecordDroppedUncarried(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	x := legacyRecord("x", "p", "STANDARD", 2*gib, day(2026, 1, 5))
	withX, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{x}}, p, adoptNow)
	trimmedY := LedgerState{Carried: map[string]CarriedTotals{
		"p": {Records: 1, SizeBytes: 4 * gib, First: day(2026, 2, 1), Last: day(2026, 2, 1)},
	}}
	for name, steps := range map[string][]LedgerState{
		"the drop seen":     {{}, trimmedY},
		"the drop not seen": {trimmedY},
	} {
		t.Run(name, func(t *testing.T) {
			got := adoptSteps(withX, p, steps...)
			require.NoError(t, got.Validate())
			assert.Equal(t, 6*gib, representedBytes(got, "p"))
			assert.Equal(t, got, adoptSteps(got, p, trimmedY), "adopting again adopts nothing")
		})
	}
}

// firstMonthList is what e books at list prices in the calendar month from
// its start, a month's first day.
func firstMonthList(e AccrualEntry) float64 {
	return e.Cost(e.Start, e.Start.AddDate(0, 1, 0)).Total().ListCost
}

// TestAdoptLegacy_FloorsTheFirstCalendarSpan pins #2455: what an adopted
// entry books from its start to a calendar month on (firstMonthList) is at
// least what its record cost, where the record was dearer. Storage accrues
// by calendar day, as S3 bills it, so that span is a month of storage only
// where the two calendar months it runs over are as long. The floor
// compared the record with a flat month (firstMonth): the span booked about
// 5% of a month's storage less than the record from 02-15. Compared with
// the span alone, an entry from 01-15 booked less over its life than
// v0.53.0 booked for it, and one from 01-31, whose span ends in March, about
// 10% of a month's storage less (the #2456 review). So floor books the rest
// over the lesser of the two: the span books exactly the record's cost from
// a short month, and a little more from a long one, and no entry's total is
// less than v0.53.0's arithmetic makes it (the floor against a flat month,
// on the entry the record's pricing makes). Each start is a fixed instant,
// so the test doesn't move with the run's date (#2446).
func TestAdoptLegacy_FloorsTheFirstCalendarSpan(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	life := func(e AccrualEntry) float64 { return e.Cost(e.Start, e.Start.AddDate(10, 0, 0)).Total().ListCost }
	for _, tt := range []struct {
		name string
		at   time.Time
		long bool // the span holds more than a month of storage
	}{
		{"02-15, February then March", time.Date(2027, 2, 15, 12, 0, 0, 0, time.UTC), false},
		{"04-15, a 30-day month then a 31-day one", time.Date(2027, 4, 15, 12, 0, 0, 0, time.UTC), false},
		{"12-10, December then January", time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), false},
		{"02-01, the whole of February", day(2027, 2, 1), false},
		{"01-15, January then February", time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC), true},
		{"01-31, January into March", time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := legacyRecord("r", "p", "STANDARD", 100*gib, tt.at) // its cost below any month's: floor books nothing
			r := base
			r.Cost, r.OriginalCost = 5, 5 // over 100 GiB of STANDARD's month at the table's price, $2.30: requests it counted
			got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{r}}, p, adoptNow)
			e, ok := entriesByID(t, got)[AccrualID(r)]
			require.True(t, ok, "r is adopted")
			require.Equal(t, AccrualAdopted, e.Origin)
			require.Greater(t, recordedList(r), 1.5*e.monthly(e.PricedBytes(), e.Objects).ListCost,
				"the record is dearer than any first span's storage, or the test tests nothing")

			unfloored, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{base}}, p, adoptNow)
			u, ok := entriesByID(t, unfloored)[AccrualID(base)]
			require.True(t, ok, "base is adopted")
			require.Equal(t, u.Rate, e.Rate, "in us-east-1, with no evidence, the table prices both: only the floor differs")
			main := life(u) + max(recordedList(r)-u.firstMonth(), 0) // v0.53.0's: the rest over a flat month, once
			// The baseline is made of firstMonth and Cost, which a change to
			// both would move together, so it is pinned to what v0.53.0 booked
			// too: from a start in a year that isn't a leap year, 120 calendar
			// months of $2.30 storage and the record's $5 less a flat month of
			// it, $2.70, once (the #2456 review, round 2).
			require.InDelta(t, 278.70, main, 1e-9, "v0.53.0's ten-year total")
			assert.GreaterOrEqual(t, life(e), main-1e-9, "it books no less over its life than v0.53.0 did")

			if tt.long {
				assert.GreaterOrEqual(t, firstMonthList(e), recordedList(r)-1e-12, "its first calendar span books at least what the record cost")
				assert.InDelta(t, main, life(e), 1e-9, "and over its life what v0.53.0 did")
				return
			}
			assert.InDelta(t, recordedList(r), firstMonthList(e), 1e-12, "its first calendar span books what the record cost")
		})
	}
}

// liveEntry is an entry this build recorded in region, in class, priced from
// the AWS Price List at k times the table's storage price.
func liveEntry(id, region string, class config.StorageClass, k float64) AccrualEntry {
	e := testEntry(id, "evidence", class, gib, 1, day(2027, 1, 2))
	e.Region, e.Rate.Source, e.MinDays = region, RateLive, pricingfallback.MinStorageDays(class)
	e.Rate.List, e.Rate.Net = k*e.Rate.List, k*e.Rate.Net
	return e
}

// TestAdoptLegacy_FloorsTheFirstMonth: with no Price List, a record's own
// list cost floors what its entry books in its first month, so adoption
// never counts less for a record than the legacy ledger did (the #1768
// review). What made it dearer than the table isn't recorded: its region's
// prices (the table is us-east-1's) or requests for objects beyond the count
// adoption assumes.
//   - Outside us-east-1, the monthly prices (storage, STANDARD's for the
//     archive overhead, the monitoring fee) are scaled up as far as the
//     record was dearer, which errs high (the #1768 review, round 3), but no
//     further than the dearest region charges for each (maxRegionalPremium):
//     a #1391 record, charged at Deep Archive's staging rate, was dearer by
//     up to ×21, and accrued that every month (#2266). The requests are
//     scaled by as much as the record was dearer, and the rest is booked
//     once.
//   - In us-east-1, the prices are the table's, and the rest is requests,
//     booked once.
//
// The ledger's live-priced entries in the record's region and class are
// evidence of its region's prices. Outside us-east-1 they price its storage,
// as far as maxRegionalPremium, past what the record's cost scales it where
// that is less (the #1768 review, round 5: capped at the record's cost, a
// record whose requests were a small part of it accrued ×0.62 to ×0.92 its
// region's price, with that price in the ledger), and below it where that is
// more (#2266: the rest of the record's cost is booked once). In us-east-1,
// whose prices the table holds, they raise its storage prices as far as they
// show them dearer, never lower them, and no further than ×1.10 the table's
// (round 8: capped at the record's cost there, an entry priced ×50 raised a
// record of many small objects to ×30). A record that cost less, or in
// another currency, is priced from the table.
func TestAdoptLegacy_FloorsTheFirstMonth(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	record := func(region, class string, cost float64) CostRecord {
		r := legacyRecord("r", "p", class, 10*gib, day(2027, 2, 1))
		r.Region, r.Cost, r.OriginalCost = region, cost, cost
		return r
	}
	// table is r's entry at the table's prices: what adoption scales.
	table := func(r CostRecord) AccrualEntry {
		e := NewAccrualEntry(r, 0, AccrualRate{}, pricelist.Amount{}, AccrualAdopted)
		p.price(&e, even(1), adoptNow)
		return e
	}
	month := firstMonthList(table(record("us-east-1", "STANDARD", 0)))
	require.Greater(t, 0.5/month, 2.0, "the records below are dearer than the table, or the test tests nothing")
	discounted := record("sa-east-1", "STANDARD", 0.4)
	discounted.DiscountApplied = 0.1
	euro := record("sa-east-1", "STANDARD", 0.5)
	euro.Currency = "EUR"
	adopted := liveEntry("adopted", "us-east-1", config.StorageClassStandard, 1.5)
	adopted.Origin = AccrualAdopted
	notLive := liveEntry("table", "us-east-1", config.StorageClassStandard, 1.5)
	notLive.Rate.Source = RateTable
	recordedAs := liveEntry("rrs", "us-east-1", config.StorageClassStandard, 1.5)
	recordedAs.RecordedClass = "reduced-redundancy"
	atTable := record("sa-east-1", "STANDARD", month) // priced as the table prices it
	dear := record("us-east-1", "STANDARD", 0.5)      // priced at the table's, and dearer: evidence can raise it
	atTableUSE1 := record("us-east-1", "STANDARD", month)
	littleDear := record("us-east-1", "STANDARD", 1.04*month)

	// dearer is a k that scales r's table prices to its own cost, and bounded
	// that k, each monthly price no further than its class's ceiling
	// (maxRegionalPremium): the record's, and STANDARD's for the archive
	// overhead.
	const dearer, bounded = -1, -2
	for _, tt := range []struct {
		name     string
		r        CostRecord
		evidence []AccrualEntry
		k        float64 // the monthly prices' scale, or dearer, or bounded
		source   string
	}{
		{"us-east-1, its requests", record("us-east-1", "STANDARD", 0.5), nil, 1, RateTable},
		{"another region", record("sa-east-1", "STANDARD", 0.5), nil, bounded, RateRegional},
		{"no region", record("", "STANDARD", 0.5), nil, bounded, RateRegional},
		// Elsewhere, the evidence is the region's price, below the record's
		// cost over the table's as well: the rest is booked once (#2266).
		{"elsewhere, evidence lowers it", record("sa-east-1", "STANDARD", 0.5),
			[]AccrualEntry{liveEntry("e", "sa-east-1", config.StorageClassStandard, 1.5)}, 1.5, RateRegional},
		{"evidence raises it", dear, []AccrualEntry{liveEntry("e", "us-east-1", config.StorageClassStandard, 1.05)}, 1.05, RateRegional},
		{"the dearest evidence", dear, []AccrualEntry{
			liveEntry("e1", "us-east-1", config.StorageClassStandard, 1.08),
			liveEntry("e2", "us-east-1", config.StorageClassStandard, 1.03),
		}, 1.08, RateRegional},
		// Evidence raises a price no further than ×1.10 in us-east-1, however
		// much dearer the record was, and than maxRegionalPremium elsewhere
		// (the #1768 review, round 4: evidence priced ×50 made a record
		// accrue ×28 its cost a year; round 8, in us-east-1).
		{"evidence no dearer than ×1.10", dear, []AccrualEntry{liveEntry("e", "us-east-1", config.StorageClassStandard, 1.5)}, tablePremium, RateRegional},
		{"evidence ×50, no dearer than ×1.10", dear, []AccrualEntry{liveEntry("e", "us-east-1", config.StorageClassStandard, 50)}, tablePremium, RateRegional},
		// ×1.10 bounds the record's cost over the table's, never loosens it:
		// in us-east-1 a record priced as the table prices it (k = 1) keeps
		// the table's prices, and one a little dearer is raised no further
		// than its own cost (the #1768 review, round 8).
		{"us-east-1, evidence of a record at the table's price", atTableUSE1, []AccrualEntry{liveEntry("e", "us-east-1", config.StorageClassStandard, 1.05)}, 1, RateTable},
		{"us-east-1, evidence past the record's cost", littleDear, []AccrualEntry{liveEntry("e", "us-east-1", config.StorageClassStandard, 1.08)}, dearer, RateRegional},
		{"elsewhere, evidence past the ceiling, a record dearer still", record("sa-east-1", "STANDARD", 0.5),
			[]AccrualEntry{liveEntry("e", "sa-east-1", config.StorageClassStandard, 50)}, maxRegionalPremium(config.StorageClassStandard), RateRegional},
		{"elsewhere, evidence past the ceiling", atTable, []AccrualEntry{liveEntry("e", "sa-east-1", config.StorageClassStandard, 50)}, maxRegionalPremium(config.StorageClassStandard), RateRegional},
		// A record priced as the table prices it (k = 1: its machine had no
		// pricing:GetProducts) is raised to its region's price where the
		// ledger shows it (the #1768 review, round 5), and with no evidence
		// keeps the table's, below the region's (known limit 13).
		{"evidence of a record at the table's price", atTable, []AccrualEntry{liveEntry("e", "sa-east-1", config.StorageClassStandard, 1.76)}, 1.76, RateRegional},
		{"a record at the table's price, no evidence", atTable, nil, 1, RateTable},
		{"evidence of another region", dear, []AccrualEntry{liveEntry("e", "us-west-1", config.StorageClassStandard, 1.5)}, 1, RateTable},
		{"evidence of another class", dear, []AccrualEntry{liveEntry("e", "us-east-1", config.StorageClassGlacier, 1.5)}, 1, RateTable},
		{"evidence not from the Price List", dear, []AccrualEntry{notLive}, 1, RateTable},
		{"evidence of an adoption", dear, []AccrualEntry{adopted}, 1, RateTable},
		{"evidence of a class the table doesn't model", dear, []AccrualEntry{recordedAs}, 1, RateTable},
		{"evidence below the table", dear, []AccrualEntry{liveEntry("e", "us-east-1", config.StorageClassStandard, 0.8)}, 1, RateTable},
		{"cheaper than the table", record("sa-east-1", "STANDARD", month/2), nil, 1, RateTable},
		{"another currency", euro, nil, 1, RateTable},
		{"discounted: its list cost", discounted, nil, bounded, RateRegional},
		{"DEEP_ARCHIVE: the overhead's STANDARD too", record("sa-east-1", "DEEP_ARCHIVE", 0.5), nil, bounded, RateRegional},
		{"INTELLIGENT_TIERING: the monitoring fee too", record("sa-east-1", "INTELLIGENT_TIERING", 0.5), nil, bounded, RateRegional},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := adoptLegacy(AccrualLedger{Entries: tt.evidence}, LedgerState{Records: []CostRecord{tt.r}}, p, adoptNow)
			require.NoError(t, got.Validate())
			e := entriesByID(t, got)[AccrualID(tt.r)]
			plain := table(tt.r)
			recorded := recordedList(tt.r)
			s := even(tt.k)
			switch k := recorded / firstMonthList(plain); tt.k {
			case dearer:
				require.Greater(t, k, 1.0)
				s = even(k)
			case bounded:
				require.Greater(t, k, maxRegionalPremium(plain.Class), "the bound bites, or the case tests less")
				s = scale{storage: maxRegionalPremium(plain.Class), standard: maxRegionalPremium(config.StorageClassStandard),
					monitoring: maxRegionalPremium(plain.Class), requests: 1}
			}
			want := NewAccrualEntry(tt.r, 0, AccrualRate{}, pricelist.Amount{}, AccrualAdopted)
			p.price(&want, s, adoptNow)
			assert.InDelta(t, want.Rate.List, e.Rate.List, 1e-12, "its storage rate")
			assert.InDelta(t, want.Rate.StandardList, e.Rate.StandardList, 1e-12, "the archive overhead's")
			assert.InDelta(t, want.Rate.MonitoringList, e.Rate.MonitoringList, 1e-12, "the monitoring fee")
			assert.Equal(t, tt.source, e.Rate.Source)
			assert.GreaterOrEqual(t, firstMonthList(e), recorded-1e-9, "its first month is the record's at least")
			if tt.k == dearer || tt.k == bounded || tt.k == 1 {
				assert.InDelta(t, max(recorded, firstMonthList(plain)), firstMonthList(e), 1e-9, "its first month")
			}
			if tt.k == 1 && recorded > firstMonthList(plain) {
				assert.InDelta(t, plain.OneTime.ListCost+recorded-firstMonthList(plain), e.OneTime.ListCost, 1e-9, "the rest is requests")
			}
			later := e.Start.AddDate(0, 1, 0)
			assert.InDelta(t, want.Cost(later, later.AddDate(0, 1, 0)).Total().ListCost,
				e.Cost(later, later.AddDate(0, 1, 0)).Total().ListCost, 1e-12, "a later month books the recurring prices alone")
		})
	}
	t.Run("the overhead's STANDARD evidence", func(t *testing.T) {
		// An archive class's overhead is billed at STANDARD's price, so
		// STANDARD's evidence raises it, as far as ×1.10 the table's, however
		// much dearer the record was; the storage price, and its source, stay
		// the table's.
		r := record("us-east-1", "DEEP_ARCHIVE", 0.5)
		plain := table(r)
		k := recordedList(r) / firstMonthList(plain)
		require.Less(t, 10*tablePremium, k, "the record's cost would allow more, or the case tests less")
		for _, tt := range []struct {
			name     string
			evidence float64
			want     float64
		}{
			{"raises it", 1.05, 1.05},
			{"no further than ×1.10", k, tablePremium},
			{"never lowers it", 0.8, 1},
		} {
			got, _ := adoptLegacy(AccrualLedger{Entries: []AccrualEntry{liveEntry("e", "us-east-1", config.StorageClassStandard, tt.evidence)}},
				LedgerState{Records: []CostRecord{r}}, p, adoptNow)
			e := entriesByID(t, got)[AccrualID(r)]
			assert.InDelta(t, tt.want*plain.Rate.StandardList, e.Rate.StandardList, 1e-15, tt.name)
			assert.InDelta(t, plain.Rate.List, e.Rate.List, 1e-15, "%s: its storage, the table's", tt.name)
			assert.Equal(t, RateTable, e.Rate.Source, tt.name)
		}
	})
	t.Run("the overhead's STANDARD evidence, a record at the table's price", func(t *testing.T) {
		// In us-east-1, k = 1 bounds the overhead as it does the storage
		// price: STANDARD's evidence doesn't raise it.
		r := record("us-east-1", "DEEP_ARCHIVE", 0)
		plain := table(r)
		r.Cost = firstMonthList(plain) // priced as the table prices it: k = 1
		r.OriginalCost = r.Cost
		got, _ := adoptLegacy(AccrualLedger{Entries: []AccrualEntry{liveEntry("e", "us-east-1", config.StorageClassStandard, 1.05)}},
			LedgerState{Records: []CostRecord{r}}, p, adoptNow)
		e := entriesByID(t, got)[AccrualID(r)]
		assert.InDelta(t, plain.Rate.StandardList, e.Rate.StandardList, 1e-15, "the overhead, the table's")
		assert.InDelta(t, plain.Rate.List, e.Rate.List, 1e-15, "its storage, the table's")
		assert.Equal(t, RateTable, e.Rate.Source)
	})
	t.Run("the overhead's STANDARD evidence, elsewhere", func(t *testing.T) {
		// Outside us-east-1, STANDARD's evidence prices the overhead: past the
		// record's cost, as far as maxRegionalPremium, and below the table's
		// where it shows the region cheaper (#2266).
		r := record("sa-east-1", "DEEP_ARCHIVE", 0)
		plain := table(r)
		r.Cost = firstMonthList(plain) // priced as the table prices it: k = 1
		r.OriginalCost = r.Cost
		for _, tt := range []struct {
			name     string
			evidence float64
			want     float64
		}{
			{"raises it", 1.76, 1.76},
			{"as far as the ceiling", 50, maxRegionalPremium(config.StorageClassStandard)},
			{"lowers it", 0.8, 0.8},
		} {
			got, _ := adoptLegacy(AccrualLedger{Entries: []AccrualEntry{liveEntry("e", "sa-east-1", config.StorageClassStandard, tt.evidence)}},
				LedgerState{Records: []CostRecord{r}}, p, adoptNow)
			e := entriesByID(t, got)[AccrualID(r)]
			assert.InDelta(t, tt.want*plain.Rate.StandardList, e.Rate.StandardList, 1e-15, tt.name)
			assert.InDelta(t, plain.Rate.List, e.Rate.List, 1e-15, "%s: its storage, the table's", tt.name)
		}
	})
	t.Run("parts, scaled as the rest", func(t *testing.T) {
		// Outside us-east-1, every request price is scaled: DEEP_ARCHIVE's
		// parts', billed apart from its PUTs, as well. Under a PUT override
		// and a request discount, the parts keep the discount, at the scaled
		// price, and the rest of the record's cost, which the bounded monthly
		// prices leave (#2266), is booked at list.
		put := 0.004
		c := accrualPricer{contract: pricelist.NewContract(&config.PricingConfig{
			Discounts:      []config.Discount{{Name: "EDP", Percent: 10, Components: []string{config.PriceComponentRequests}}},
			PriceOverrides: map[config.StorageClass]config.PriceOverride{config.StorageClassDeepArchive: {PutPer1000: &put}},
		})}
		r := record("sa-east-1", "DEEP_ARCHIVE", 0.5)
		plain := table(r)
		k := recordedList(r) / firstMonthList(plain)
		bytes := plain.PricedBytes()
		objects := AssumedObjects(float64(bytes) / (1 << 30))
		reqs := pricingfallback.RequestsToUpload(config.StorageClassDeepArchive, objects, float64(bytes)/float64(objects))
		require.Positive(t, reqs.Parts, "the objects are uploaded in parts, or the case tests nothing")
		got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{r}}, c, adoptNow)
		e := entriesByID(t, got)[AccrualID(r)]
		puts := pricingfallback.PutRequestPrice(config.StorageClassDeepArchive) * reqs.Puts / 1000
		parts := pricingfallback.PartRequestPrice(config.StorageClassDeepArchive) * reqs.Parts / 1000
		rest := recordedList(r) - k*(puts+parts) - e.Cost(e.Start, e.Start.AddDate(0, 1, 0)).Storage.ListCost
		require.Positive(t, rest, "the monthly prices are bounded, or the case tests less")
		assertAmount(t, k*(puts+parts)+rest, put*reqs.Puts/1000+0.9*k*parts+rest, e.OneTime, "the PUTs at the user's price, the parts discounted, the rest at list")
	})
	t.Run("under a contract", func(t *testing.T) {
		c := accrualPricer{contract: pricelist.NewContract(&config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 10}}})}
		for _, region := range []string{"sa-east-1", "us-east-1"} {
			got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{record(region, "STANDARD", 0.5)}}, c, adoptNow)
			require.Len(t, got.Entries, 1)
			e := got.Entries[0]
			total := e.Cost(e.Start, e.Start.AddDate(0, 1, 0)).Total()
			assert.InDelta(t, 0.5, total.ListCost, 1e-9, "%s: floored at list", region)
			assert.InDelta(t, 0.45, total.NetCost, 1e-9, "%s: and the contract applies to all of it", region)
		}
	})
	t.Run("under a request price override", func(t *testing.T) {
		// The user's price is for the requests adoption counts; the rest of
		// the record's cost is booked at list, net as well.
		put := 0.001
		c := accrualPricer{contract: pricelist.NewContract(&config.PricingConfig{PriceOverrides: map[config.StorageClass]config.PriceOverride{
			config.StorageClassStandard: {PutPer1000: &put},
		}})}
		r := record("us-east-1", "STANDARD", 0.5)
		plain := NewAccrualEntry(r, 0, AccrualRate{}, pricelist.Amount{}, AccrualAdopted)
		c.price(&plain, even(1), adoptNow)
		require.Less(t, plain.OneTime.NetCost, plain.OneTime.ListCost, "the override prices its requests, or the case tests nothing")
		got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{r}}, c, adoptNow)
		require.Len(t, got.Entries, 1)
		e := got.Entries[0]
		rest := 0.5 - firstMonthList(plain)
		assert.InDelta(t, 0.5, firstMonthList(e), 1e-9, "floored at list")
		assertAmount(t, plain.OneTime.ListCost+rest, plain.OneTime.NetCost+rest, e.OneTime, "the rest, at list")
	})

	t.Run("carried totals", func(t *testing.T) {
		// The totals keep no region: the storage price is scaled to what the
		// records cost, as far as STANDARD's ceiling, whatever the evidence,
		// and the rest is booked once (#2278).
		carried := CarriedTotals{Records: 2, SizeBytes: 10 * gib, Cost: 1, DiscountApplied: 0.2, First: day(2026, 3, 1), Last: day(2026, 3, 2)}
		legacy := LedgerState{Carried: map[string]CarriedTotals{"q": carried}}
		for name, evidence := range map[string][]AccrualEntry{
			"no evidence":   nil,
			"some evidence": {liveEntry("e", "eu-west-2", config.StorageClassStandard, 1.5)},
		} {
			t.Run(name, func(t *testing.T) {
				got, _ := adoptLegacy(AccrualLedger{Entries: evidence}, legacy, p, adoptNow)
				var c []AccrualEntry
				for _, e := range got.Entries {
					if e.Origin == AccrualCarried {
						c = append(c, e)
					}
				}
				require.Len(t, c, 1)
				assert.InDelta(t, 1.2, firstMonthList(c[0]), 1e-9, "the carried records' list cost, for the whole of them")
				require.Greater(t, p.carriedFloor(carried, adoptNow), maxRegionalPremium(config.StorageClassStandard), "the ceiling bites, or the case tests less")
				assert.InDelta(t, maxRegionalPremium(config.StorageClassStandard)*pricingfallback.StoragePrice(config.StorageClassStandard), c[0].Rate.List, 1e-12)
				assert.Equal(t, RateRegional, c[0].Rate.Source)
			})
		}
	})
}

// TestAdoptLegacy_PricesFromThePriceList: a legacy record is adopted at the
// Price List's prices for its region and class where the Price List gives
// them, as an upload's own entry is priced, so its rate is exact (the #1768
// review, round 3: at the table's, sa-east-1 STANDARD accrued ×0.604 over a
// year). Its first month is still the record's at least. Where the Price
// List doesn't give them, a record outside us-east-1 is priced up to its own
// cost, every price scaled, each monthly one no further than its class's
// ceiling (maxRegionalPremium, #2266), and one in us-east-1 at the table's
// prices.
func TestAdoptLegacy_PricesFromThePriceList(t *testing.T) {
	listed := map[regionClass]float64{
		{region: "sa-east-1", class: config.StorageClassStandard}:           0.0405,
		{region: "sa-east-1", class: config.StorageClassDeepArchive}:        0.0032,
		{region: "sa-east-1", class: config.StorageClassIntelligentTiering}: 0.0405,
		{region: "us-east-1", class: config.StorageClassStandard}:           0.023,
		{region: "eu-west-3", class: config.StorageClassDeepArchive}:        0.0018, // and not its STANDARD
		{region: "ca-west-1", class: config.StorageClassStandard}:           0.02,   // below the table's
		{region: "ap-east-1", class: config.StorageClassStandard}:           0,      // free, which no region is
		{region: "me-south-1", class: config.StorageClassStandard}:          -1,
	}
	var asked []string
	live := func(class config.StorageClass, region string) (float64, liveAnswer) {
		asked = append(asked, region)
		if region == "eu-south-2" { // can't be reached yet
			return 0, liveLater
		}
		v, ok := listed[regionClass{region: region, class: class}]
		if !ok {
			return 0, liveNone
		}
		return v, livePriced
	}
	withLive := accrualPricer{contract: pricelist.NewContract(nil), live: live}
	tableOnly := accrualPricer{contract: pricelist.NewContract(nil)}
	record := func(region, class string, cost float64) CostRecord {
		r := legacyRecord("r", "p", class, 10*gib, day(2027, 2, 1))
		r.Region, r.Cost, r.OriginalCost = region, cost, cost
		return r
	}
	plain := func(r CostRecord) AccrualEntry {
		e := NewAccrualEntry(r, 0, AccrualRate{}, pricelist.Amount{}, AccrualAdopted)
		tableOnly.price(&e, even(1), adoptNow)
		return e
	}
	stdTable := pricingfallback.StoragePrice(config.StorageClassStandard)
	fee := pricingfallback.IntelligentTieringMonitoringFee
	for _, tt := range []struct {
		name          string
		p             accrualPricer
		r             CostRecord
		list, std     float64 // the storage rate and the overhead's; 0 is the record's over the table's, bounded
		monitoring    float64
		source        string
		firstIsRecord bool
	}{
		{"sa-east-1 STANDARD", withLive, record("sa-east-1", "STANDARD", 0.5), 0.0405, 0, 0, RateLive, true},
		{"sa-east-1 DEEP_ARCHIVE, its overhead too", withLive, record("sa-east-1", "DEEP_ARCHIVE", 0.5), 0.0032, 0.0405, 0, RateLive, true},
		{"sa-east-1 INTELLIGENT_TIERING, the fee the table's", withLive, record("sa-east-1", "INTELLIGENT_TIERING", 0.5), 0.0405, 0, fee, RateLive, true},
		{"us-east-1", withLive, record("us-east-1", "STANDARD", 0.5), 0.023, 0, 0, RateLive, true},
		{"dearer than the record", withLive, record("sa-east-1", "STANDARD", 0.0001), 0.0405, 0, 0, RateLive, false},
		{"no Price List: the record's over the table's", tableOnly, record("sa-east-1", "STANDARD", 0.5), 0, 0, 0, RateRegional, true},
		{"its overhead not listed", withLive, record("eu-west-3", "DEEP_ARCHIVE", 0.5), 0, 0, 0, RateRegional, true},
		{"a region not listed", withLive, record("ap-south-2", "STANDARD", 0.5), 0, 0, 0, RateRegional, true},
		{"a class the table doesn't model", withLive, record("sa-east-1", "reduced-redundancy", 0.5), 0, 0, 0, RateRegional, true},
		// A price of 0 would make the entry free (the #1768 review, round 4).
		{"a price of 0", withLive, record("ap-east-1", "STANDARD", 0.5), 0, 0, 0, RateRegional, true},
		{"a price below 0", withLive, record("me-south-1", "STANDARD", 0.5), 0, 0, 0, RateRegional, true},
		{"us-east-1, no Price List: the table's", tableOnly, record("us-east-1", "STANDARD", 0.5), stdTable, 0, 0, RateTable, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{tt.r}}, tt.p, adoptNow)
			require.NoError(t, got.Validate())
			e := entriesByID(t, got)[AccrualID(tt.r)]
			base := plain(tt.r)
			k := recordedList(tt.r) / firstMonthList(base)
			want := func(v, scaled float64, class config.StorageClass) float64 {
				if v == 0 {
					return min(k, maxRegionalPremium(class)) * scaled
				}
				return v
			}
			class := config.StorageClass(cmp.Or(base.RecordedClass, string(base.Class)))
			assert.InDelta(t, want(tt.list, base.Rate.List, class), e.Rate.List, 1e-12, "its storage rate")
			if hasStandardOverhead(e.Class) {
				assert.InDelta(t, want(tt.std, base.Rate.StandardList, config.StorageClassStandard), e.Rate.StandardList, 1e-12, "the archive overhead's")
			}
			if base.Rate.MonitoringList > 0 {
				assert.InDelta(t, want(tt.monitoring, base.Rate.MonitoringList, class), e.Rate.MonitoringList, 1e-12, "the monitoring fee")
			}
			assert.Equal(t, tt.source, e.Rate.Source)
			if tt.firstIsRecord {
				assert.InDelta(t, recordedList(tt.r), firstMonthList(e), 1e-9, "its first month is the record's")
			} else {
				assert.Greater(t, firstMonthList(e), recordedList(tt.r), "the Price List's rate, though the record cost less")
				assertAmount(t, base.OneTime.ListCost, base.OneTime.NetCost, e.OneTime, "its requests, the table's, not scaled with its storage")
			}
		})
	}

	t.Run("with evidence", func(t *testing.T) {
		// The ledger's evidence is left out of a price the Price List gives,
		// and so is the record's cost: the rate is exactly the Price List's,
		// as an upload's own entry's is (the #1768 review, round 5: an entry
		// priced ×50 raised a live adoption to the record's cost over the
		// table's, ×30 for us-west-2 DEEP_ARCHIVE/1000).
		for _, tt := range []struct {
			name     string
			r        CostRecord
			evidence float64
		}{
			{"as the Price List prices it", record("sa-east-1", "STANDARD", 0.6), 0.0405 / stdTable},
			{"below the Price List's", record("sa-east-1", "STANDARD", 0.6), 1.5},
			{"above the Price List's", record("sa-east-1", "STANDARD", 0.6), 2},
			{"×50", record("sa-east-1", "STANDARD", 0.6), 50},
			{"above a Price List below the table", record("ca-west-1", "STANDARD", 0.6), 0.95},
		} {
			t.Run(tt.name, func(t *testing.T) {
				base := plain(tt.r)
				k := recordedList(tt.r) / firstMonthList(base)
				require.Greater(t, k, 2.0, "the record's cost would allow a raise, or the case tests nothing")
				ledger := AccrualLedger{Entries: []AccrualEntry{liveEntry("e", tt.r.Region, config.StorageClassStandard, tt.evidence)}}
				got, _ := adoptLegacy(ledger, LedgerState{Records: []CostRecord{tt.r}}, withLive, adoptNow)
				e := entriesByID(t, got)[AccrualID(tt.r)]
				assert.Equal(t, listed[regionClass{region: tt.r.Region, class: config.StorageClassStandard}], e.Rate.List, "the Price List's price, exactly")
				assert.Equal(t, RateLive, e.Rate.Source)
				assert.InDelta(t, recordedList(tt.r), firstMonthList(e), 1e-9, "its first month is the record's")
			})
		}
	})

	t.Run("not reached yet", func(t *testing.T) {
		// A record the Price List can't price yet (liveLater) is adopted
		// provisionally, as the table prices it, with its record's cost, for a
		// later save to re-price (the #1768 review, round 6: left for a later
		// adoption, it had no entry); the others are priced from the Price
		// List (round 5: one unreachable lookup priced every record of the
		// save by the table's rules, for good).
		later, now := record("eu-south-2", "STANDARD", 0.5), record("sa-east-1", "STANDARD", 0.5)
		later.JobID = "later"
		got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{later, now}}, withLive, adoptNow)
		byID := entriesByID(t, got)
		require.Contains(t, byID, AccrualID(later), "adopted")
		assert.Equal(t, RateRegional, byID[AccrualID(later)].Rate.Source, "as the table prices it")
		assert.Equal(t, &AccrualProvisional{RecordedList: recordedList(later)}, byID[AccrualID(later)].Provisional)
		assert.Equal(t, RateLive, byID[AccrualID(now)].Rate.Source)
		assert.Nil(t, byID[AccrualID(now)].Provisional)
		view, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{later}}, tableOnly, adoptNow)
		assert.Equal(t, RateRegional, entriesByID(t, view)[AccrualID(later)].Rate.Source, "a load's view prices it by the table's rules meanwhile")
	})

	t.Run("no region asks nothing", func(t *testing.T) {
		asked = nil
		got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{record("", "STANDARD", 0.5)}}, withLive, adoptNow)
		require.Len(t, got.Entries, 1)
		assert.Empty(t, asked, "a record of no region has no price to look up")
		assert.Equal(t, RateRegional, got.Entries[0].Rate.Source)
	})
}

// TestApplyOwnEntries: a writer's own entries applied to a fresh read: one
// the read lacks is added, one its digest dropped is left out, and one the
// read holds as an adoption of its record (another writer loaded between the
// record's save and the entry's) takes it over, with what the upload
// measured, which the adoption couldn't know.
func TestApplyOwnEntries(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	r := legacyRecord("j1", "p", "DEEP_ARCHIVE", 4*gib, day(2027, 1, 3))
	r.StoredBytes = 3 * gib
	adopted := p.adoptedEntry(r, nil, adoptNow)
	adopted.StoredBytes = 0 // an old binary's rewrite dropped it (R5)
	adopted.AccrueFrom = day(2027, 3, 1)
	own := NewAccrualEntry(r, 30, tableRate(config.StorageClassDeepArchive, 1), pricelist.NewAmount(0.01, 0.01), AccrualFromRecord)
	added := testEntry("new", "p", config.StorageClassStandard, gib, 1, day(2027, 2, 1))
	dropped := testEntry("gone", "p", config.StorageClassStandard, gib, 1, day(2027, 1, 1))

	fresh := AccrualLedger{
		Entries: []AccrualEntry{adopted},
		Digests: map[string]AccrualDigest{"p": {SettledThrough: day(2027, 3, 1), Dropped: []AccrualDropped{{ID: "gone"}}}},
	}
	got, err := applyOwnEntries(fresh, []AccrualEntry{own, added, dropped}, LedgerState{Records: []CostRecord{r}})
	require.NoError(t, err)
	require.NoError(t, got.Validate())
	byID := entriesByID(t, got)
	require.Len(t, byID, 2)
	took := byID[own.ID]
	assert.Equal(t, AccrualFromRecord, took.Origin)
	assert.EqualValues(t, 30, took.Objects)
	assert.Equal(t, 3*gib, took.StoredBytes)
	assert.Equal(t, own.Rate, took.Rate)
	assert.Equal(t, day(2027, 3, 1), took.AccrueFrom, "the settled stretch stays settled")
	assert.Contains(t, byID, "new")

	_, err = applyOwnEntries(AccrualLedger{Entries: []AccrualEntry{own}}, []AccrualEntry{own}, LedgerState{Records: []CostRecord{r}})
	require.NoError(t, err, "a retry after a partial write applies again cleanly")
}

// TestApplyOwnEntries_ARecordThatLeft: an entry this process hasn't saved,
// whose record has left the legacy ledger since its save, is left out when
// the record is one of the carried totals adoption has already seen (a
// carried entry stands for it), and is added otherwise, for adoption to mark.
func TestApplyOwnEntries_ARecordThatLeft(t *testing.T) {
	rec := legacyRecord("inside", "p", "STANDARD", gib, day(2027, 1, 5))
	inside := testEntry(AccrualID(rec), "p", config.StorageClassStandard, gib, 1, rec.Timestamp)
	outside := testEntry("outside", "p", config.StorageClassStandard, gib, 1, day(2027, 2, 5))
	fresh := AccrualLedger{Digests: map[string]AccrualDigest{"p": {
		Carried: AccrualSeen{Records: 3, Bytes: 3 * gib, First: day(2027, 1, 1), Last: day(2027, 1, 31)},
	}}}
	got, err := applyOwnEntries(fresh, []AccrualEntry{inside, outside}, LedgerState{})
	require.NoError(t, err)
	byID := entriesByID(t, got)
	assert.NotContains(t, byID, inside.ID)
	assert.Contains(t, byID, "outside")

	kept, err := applyOwnEntries(fresh, []AccrualEntry{inside}, LedgerState{Records: []CostRecord{rec}})
	require.NoError(t, err)
	assert.Len(t, kept.Entries, 1, "a record still in the legacy ledger: its entry is added")
}

// TestApplyOwnEntries_InsideTheMostCarried: an entry this process holds
// whose record left into totals since rolled back (a backup restored), which
// held it at most, is left out as well: a carried entry stands for it, made
// when the totals held it.
func TestApplyOwnEntries_InsideTheMostCarried(t *testing.T) {
	rec := legacyRecord("inside", "p", "STANDARD", gib, day(2027, 1, 20))
	inside := testEntry(AccrualID(rec), "p", config.StorageClassStandard, gib, 1, rec.Timestamp)
	fresh := AccrualLedger{Digests: map[string]AccrualDigest{"p": {
		Carried:     AccrualSeen{Records: 1, Bytes: gib, First: day(2027, 1, 1), Last: day(2027, 1, 1)},
		CarriedPeak: AccrualSeen{Records: 3, Bytes: 3 * gib, First: day(2027, 1, 1), Last: day(2027, 1, 31)},
	}}}
	got, err := applyOwnEntries(fresh, []AccrualEntry{inside}, LedgerState{})
	require.NoError(t, err)
	assert.Empty(t, got.Entries)
}

// TestAccrualMerge_Commutes: two writers' saves, applied to the store in
// either order, leave the same ledger (#1472's acceptance): each applies its
// own entries to a fresh read, adopts, and settles. Each writer's record is
// adopted by the other's save when it gets there first, and its own entry
// then takes the adoption over.
//
// The settled past is as it was settled: an adoption settled before its
// record's entry arrives, a month after the record at least, keeps the
// table's pricing for that stretch.
func TestAccrualMerge_Commutes(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	ra := legacyRecord("a", "p", "STANDARD", gib, day(2027, 1, 3))
	rb := legacyRecord("b", "q", "GLACIER", 2*gib, day(2027, 1, 4))
	rOld := legacyRecord("old", "p", "STANDARD_IA", gib, day(2026, 11, 4))
	ea := NewAccrualEntry(ra, 1, tableRate(config.StorageClassStandard, 1), pricelist.Amount{}, AccrualFromRecord)
	eb := NewAccrualEntry(rb, 2, tableRate(config.StorageClassGlacier, 1), pricelist.Amount{}, AccrualFromRecord)
	legacy := LedgerState{Records: []CostRecord{ra, rb, rOld}}
	now := day(2027, 2, 10) // settles rOld's adoption, through 1 January
	save := func(fresh AccrualLedger, own AccrualEntry) AccrualLedger {
		l, err := applyOwnEntries(fresh, []AccrualEntry{own}, legacy)
		require.NoError(t, err)
		l, _ = adoptLegacy(l, legacy, p, now)
		l, err = l.Settle(SettlementBoundary(now), now)
		require.NoError(t, err)
		return l
	}
	ab := save(save(AccrualLedger{}, ea), eb)
	ba := save(save(AccrualLedger{}, eb), ea)
	sameLedger(t, ab, ba, "either order")
	assert.Len(t, entriesByID(t, ab), 3)
	assert.Equal(t, ab, save(ab, eb), "idempotent")
	for _, w := range [][2]time.Time{{day(2026, 11, 1), day(2027, 1, 1)}, {day(2027, 1, 1), day(2027, 7, 1)}} {
		assertSameCost(t, ab.TotalCost(w[0], w[1]), ba.TotalCost(w[0], w[1]), w[0].Format(time.DateOnly))
	}
}

// TestAdoptLegacy_RaisesToEachClassesCeiling: with no Price List answer, a
// class's evidence raises its storage price as far as its ceiling, and no
// further. A record that cost what the table prices it at (k = 1) shows the
// ceiling alone.
//   - Outside us-east-1, the ceiling is the class's maxRegionalPremium: the
//     highest premium any region charges for it, with headroom (the #1768
//     review, round 6: one ceiling of ×2 for every class held sa-east-1's
//     DEEP_ARCHIVE, ×3.232 us-east-1's, at ×2, and its records accrued ×0.75
//     to ×0.80 their price).
//   - A record of a class CargoShip doesn't model is priced as its own class,
//     with STANDARD's evidence, so its ceiling is the lower of the two
//     classes' (round 8: REDUCED_REDUNDANCY spelled as an old config could
//     spell it, EXPRESS_ONEZONE and a class no table holds took ×3.56, the
//     highest).
//   - In us-east-1, whose prices the table holds, ×1.10, or the record's
//     cost over the table's where that is lower (round 8: there the
//     evidence was capped only at k).
func TestAdoptLegacy_RaisesToEachClassesCeiling(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	for _, tt := range []struct {
		region   string
		class    string
		evidence float64 // of the class, or STANDARD's for one CargoShip doesn't model
		want     float64
	}{
		{"sa-east-1", "DEEP_ARCHIVE", 3.232, 3.232},
		{"sa-east-1", "DEEP_ARCHIVE", 50, 3.56},
		{"sa-east-1", "GLACIER", 2.125, 2.125},
		{"sa-east-1", "GLACIER", 50, 2.34},
		{"sa-east-1", "GLACIER_IR", 2.075, 2.075},
		{"sa-east-1", "GLACIER_IR", 50, 2.29},
		{"sa-east-1", "STANDARD_IA", 50, 1.95},
		{"sa-east-1", "ONEZONE_IA", 50, 1.95},
		{"sa-east-1", "INTELLIGENT_TIERING", 50, 1.94},
		{"sa-east-1", "STANDARD", 1.761, 1.761},
		{"sa-east-1", "STANDARD", 50, 1.94},
		{"sa-east-1", "REDUCED_REDUNDANCY", 1.358, 1.358},
		{"sa-east-1", "REDUCED_REDUNDANCY", 50, 1.50},
		{"sa-east-1", "reduced-redundancy", 50, 1.50},
		{"sa-east-1", "EXPRESS_ONEZONE", 50, 1.94},
		{"sa-east-1", "A_CLASS_NO_TABLE_HOLDS", 50, 1.94},
		{"us-east-1", "STANDARD", 1.05, 1.05},
		{"us-east-1", "STANDARD", 50, 1.10},
		{"us-east-1", "GLACIER", 50, 1.10},
		{"us-east-1", "DEEP_ARCHIVE", 50, 1.10},
		{"us-east-1", "REDUCED_REDUNDANCY", 50, 1.10},
	} {
		t.Run(fmt.Sprintf("%s/%s/×%g", tt.region, tt.class, tt.evidence), func(t *testing.T) {
			r := legacyRecord("r", "p", tt.class, 10*gib, day(2027, 2, 1))
			r.Region = tt.region
			plain := NewAccrualEntry(r, 0, AccrualRate{}, pricelist.Amount{}, AccrualAdopted)
			p.price(&plain, even(1), adoptNow)
			// Priced as the table prices it, k = 1, so k doesn't raise it
			// outside us-east-1; in us-east-1, where k bounds the evidence
			// too, ×2, so the ceiling bounds it.
			r.Cost = firstMonthList(plain)
			if tt.region == tableRegion {
				r.Cost *= 2
			}
			r.OriginalCost = r.Cost
			got, _ := adoptLegacy(AccrualLedger{Entries: []AccrualEntry{liveEntry("e", tt.region, plain.Class, tt.evidence)}},
				LedgerState{Records: []CostRecord{r}}, p, adoptNow)
			e := entriesByID(t, got)[AccrualID(r)]
			assert.InDelta(t, tt.want*plain.Rate.List, e.Rate.List, 1e-15, "its storage price")
			assert.Equal(t, RateRegional, e.Rate.Source)
		})
	}
}

// TestMaxRegionalPremium: a class the table of ceilings doesn't hold gets
// the highest of them, in any spelling of one it holds its own.
func TestMaxRegionalPremium(t *testing.T) {
	assert.Equal(t, 3.56, maxRegionalPremium("A_CLASS_NO_TABLE_HOLDS"), "the highest")
	assert.Equal(t, 1.50, maxRegionalPremium("REDUCED_REDUNDANCY"))
	assert.Equal(t, 1.50, maxRegionalPremium(" reduced-redundancy "))
	assert.Equal(t, 1.94, maxRegionalPremium("EXPRESS_ONEZONE"), "STANDARD's: not measured")
}

// TestAdoptLegacy_CapsTheEvidenceInUSEast1: in us-east-1, with no Price List
// answer, an entry priced ×50 raises an adoption's storage price no further
// than ×1.10 the table's, however much dearer than the table its record
// was (the #1768 review, round 8: capped only at the record's cost over the
// table's, GLACIER of 1 GiB in 1000 objects accrued at ×6.88 the table's
// rate, and DEEP_ARCHIVE at ×30, for good where the Price List refuses the
// credentials or is off).
func TestAdoptLegacy_CapsTheEvidenceInUSEast1(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	listed := regionalPricingClient{"us-east-1": {"Standard": "0.023", "Amazon Glacier": "0.0036", "Glacier Deep Archive": "0.00099"}}
	for _, class := range []config.StorageClass{config.StorageClassGlacier, config.StorageClassDeepArchive, config.StorageClassStandard} {
		t.Run(string(class), func(t *testing.T) {
			store, sibling := localTestStore(t)
			m := testManager(t, store, nil)
			m.pricingMgr.config.UseAWSPricingAPI, m.pricingMgr.pricingAPI = true, listed
			usage := []ClassUsage{{StorageClass: class, SizeBytes: gib, Objects: 1000}}
			require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up", usage, "us-east-1", "up", "p", nil))
			records := m.reporter.SnapshotRecords()
			require.Len(t, records, 1)
			own := entriesByID(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries})[AccrualID(records[0])]
			bogus := own
			bogus.ID, bogus.UploadID = "evidence", "evidence"
			bogus.Rate.List = 50 * pricingfallback.StoragePrice(class)
			got, _ := adoptLegacy(AccrualLedger{Entries: []AccrualEntry{bogus}}, LedgerState{Records: records}, accrualPricer{contract: m.pricingMgr.contract}, adoptNow)
			adopted := entriesByID(t, got)[AccrualID(records[0])]
			year := func(e AccrualEntry) float64 { return e.Cost(e.Start, e.Start.AddDate(1, 0, 0)).Total().ListCost }
			t.Logf("rate ×%.3f the table's, a year ×%.3f the record's own entry's", adopted.Rate.List/pricingfallback.StoragePrice(class), year(adopted)/year(own))
			assert.InDelta(t, 1.10*pricingfallback.StoragePrice(class), adopted.Rate.List, 1e-15, "×1.10 the table's, at most")
			assert.LessOrEqual(t, year(adopted)/year(own), 1.10+1e-9, "a year no more than ×1.10 the record's own entry's")
		})
	}
}
