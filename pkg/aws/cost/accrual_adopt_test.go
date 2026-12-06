package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// legacyRecord is an upload record as every release writes it: no stored
// size, no operation id.
func legacyRecord(job, project, class string, size int64, at time.Time) CostRecord {
	return CostRecord{
		Timestamp: at, Operation: "upload", Service: "s3", Region: "us-east-1", StorageClass: class,
		SizeBytes: size, SizeGB: float64(size) / float64(gib), Cost: 0.5, OriginalCost: 0.5, Currency: "USD",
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
// STANDARD, on their raw bytes, from the first of them. Records trimmed
// later that had entries are covered by them; records trimmed that no entry
// stood for (the pathological old-only stretch) become another.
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
	assert.Equal(t, AccrualCount{Records: 5, Bytes: 50 * gib}, migrated.Digests["p"].Carried, "counted with the entry, in one object")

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
	var residual []AccrualEntry
	for _, e := range got.Entries {
		if e.Origin == AccrualCarried && e.ID != c.ID {
			residual = append(residual, e)
		}
	}
	require.Len(t, residual, 1)
	assert.Equal(t, 3*gib, residual[0].RawBytes, "the unseen record's bytes: the carried bytes less what entries cover")
	assert.EqualValues(t, 1, residual[0].Objects)
	assert.Equal(t, AccrualCount{Records: 6, Bytes: 53 * gib}, got.Digests["p"].Carried)

	stable, _ := adoptLegacy(got, LedgerState{Carried: map[string]CarriedTotals{"p": trimmed}}, p, adoptNow)
	assert.Equal(t, got, stable)
}

// TestAdoptLegacy_PrunesTrimmedDropped: a dropped entry's id is kept only
// while its record is in the legacy ledger, where it stops the record being
// adopted again. Once the record is trimmed, the id is pruned and counted
// in the digest's Trimmed, so the carried records it stood for stay covered
// and no carried entry counts them again.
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
		// old was trimmed; later wasn't (it is newer than the newest trimmed
		// record: a snapshot taken before another writer saved it).
		Carried: map[string]CarriedTotals{"p": {Records: 1, SizeBytes: 4 * gib, First: old.Timestamp, Last: day(2026, 2, 1)}},
	}
	got, _ := adoptLegacy(l, legacy, p, adoptNow)
	require.NoError(t, got.Validate())
	d := got.Digests["p"]
	var ids []string
	for _, x := range d.Dropped {
		ids = append(ids, x.ID)
	}
	assert.ElementsMatch(t, []string{AccrualID(kept), AccrualID(later), "reconciled"}, ids,
		"only the trimmed record's id is pruned; an entry with no legacy record never is")
	assert.Equal(t, AccrualCount{Records: 1, Bytes: 4 * gib}, d.Trimmed)
	assert.Empty(t, got.Entries, "the trimmed record is covered: no carried entry, and nothing adopted again")

	again, _ := adoptLegacy(got, legacy, p, adoptNow)
	assert.Equal(t, got, again)
}

// TestAdoptLegacy_ANewerRecordIsntTrimmed: a record missing from the legacy
// snapshot because another writer saved it after the snapshot was read
// (its entry is newer than the newest record trimmed) doesn't count as a
// trimmed one, which would leave a trimmed record no entry stands for
// uncounted (errs low).
func TestAdoptLegacy_ANewerRecordIsntTrimmed(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	newer := testEntry("newer", "p", config.StorageClassStandard, 7*gib, 1, day(2026, 12, 1))
	legacy := LedgerState{Carried: map[string]CarriedTotals{"p": {Records: 1, SizeBytes: gib, First: day(2026, 1, 1), Last: day(2026, 1, 1)}}}
	got, _ := adoptLegacy(AccrualLedger{Entries: []AccrualEntry{newer}}, legacy, p, adoptNow)
	require.Len(t, got.Entries, 2)
	assert.Equal(t, AccrualCount{Records: 1, Bytes: gib}, got.Digests["p"].Carried, "the trimmed record gets a carried entry")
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
	adopted := p.adoptedEntry(r, adoptNow)
	adopted.StoredBytes = 0 // an old binary's rewrite dropped it (R5)
	adopted.AccrueFrom = day(2027, 3, 1)
	own := NewAccrualEntry(r, 30, tableRate(config.StorageClassDeepArchive, 1), pricelist.NewAmount(0.01, 0.01), AccrualFromRecord)
	added := testEntry("new", "p", config.StorageClassStandard, gib, 1, day(2027, 2, 1))
	dropped := testEntry("gone", "p", config.StorageClassStandard, gib, 1, day(2027, 1, 1))

	fresh := AccrualLedger{
		Entries: []AccrualEntry{adopted},
		Digests: map[string]AccrualDigest{"p": {SettledThrough: day(2027, 3, 1), Dropped: []AccrualDropped{{ID: "gone"}}}},
	}
	got, err := applyOwnEntries(fresh, []AccrualEntry{own, added, dropped})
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

	_, err = applyOwnEntries(AccrualLedger{Entries: []AccrualEntry{own}}, []AccrualEntry{own})
	require.NoError(t, err, "a retry after a partial write applies again cleanly")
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
		l, err := applyOwnEntries(fresh, []AccrualEntry{own})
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
