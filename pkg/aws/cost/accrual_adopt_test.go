package cost

import (
	"cmp"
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

// liveEntry is an entry this build recorded in region, in class, priced from
// the AWS Price List at k times the table's storage price.
func liveEntry(id, region string, class config.StorageClass, k float64) AccrualEntry {
	e := testEntry(id, "evidence", class, gib, 1, day(2027, 1, 2))
	e.Region, e.Rate.Source, e.MinDays = region, RateLive, pricingfallback.MinStorageDays(class)
	e.Rate.List, e.Rate.Net = k*e.Rate.List, k*e.Rate.Net
	return e
}

// TestAdoptLegacy_FloorsTheFirstMonth: a record's own list cost floors what
// its entry books in its first month, so adoption never counts less for a
// record than the legacy ledger did (the #1768 review). What made it dearer
// than the table isn't recorded: its region's prices (the table is
// us-east-1's) or requests for objects beyond the count adoption assumes. So
// its prices are scaled up as far as it was dearer, but no further than the
// ledger's live-priced entries show its region's class priced above the
// table: storage, STANDARD's for the archive overhead, and the monitoring
// fee, which every month books, and requests. The rest is requests, booked
// once (the #1768 review, round 2). A record that cost less, or in another
// currency, is priced from the table.
func TestAdoptLegacy_FloorsTheFirstMonth(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	record := func(region, class string, cost float64) CostRecord {
		r := legacyRecord("r", "p", class, 10*gib, day(2027, 2, 1))
		r.Region, r.Cost, r.OriginalCost = region, cost, cost
		return r
	}
	table := func(r CostRecord) AccrualEntry {
		got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{r}}, p, adoptNow)
		require.Len(t, got.Entries, 1)
		return got.Entries[0]
	}
	month := firstMonthList(table(record("us-east-1", "STANDARD", 0)))
	require.Greater(t, 0.5/month, 2.0, "the records below are dearer than the table, or the test tests nothing")
	discounted := record("sa-east-1", "STANDARD", 0.4)
	discounted.DiscountApplied = 0.1
	euro := record("sa-east-1", "STANDARD", 0.5)
	euro.Currency = "EUR"
	adopted := liveEntry("adopted", "sa-east-1", config.StorageClassStandard, 1.5)
	adopted.Origin = AccrualAdopted
	notLive := liveEntry("table", "sa-east-1", config.StorageClassStandard, 1.5)
	notLive.Rate.Source = RateTable
	recordedAs := liveEntry("rrs", "sa-east-1", config.StorageClassStandard, 1.5)
	recordedAs.RecordedClass = "reduced-redundancy"

	for _, tt := range []struct {
		name     string
		r        CostRecord
		evidence []AccrualEntry
		k        float64 // the recurring prices' scale
		first    float64 // the first month's list cost; 0 is the record's
		source   string
	}{
		{"us-east-1, its requests", record("us-east-1", "STANDARD", 0.5), nil, 1, 0, RateTable},
		{"another region, no evidence", record("sa-east-1", "STANDARD", 0.5), nil, 1, 0, RateTable},
		{"another region, priced above the table", record("sa-east-1", "STANDARD", 0.5),
			[]AccrualEntry{liveEntry("e", "sa-east-1", config.StorageClassStandard, 1.5)}, 1.5, 0, RateRegional},
		{"the dearest evidence", record("sa-east-1", "STANDARD", 0.5), []AccrualEntry{
			liveEntry("e1", "sa-east-1", config.StorageClassStandard, 1.3),
			liveEntry("e2", "sa-east-1", config.StorageClassStandard, 1.6),
		}, 1.6, 0, RateRegional},
		{"no further than the record's cost", record("sa-east-1", "STANDARD", 0.5),
			[]AccrualEntry{liveEntry("e", "sa-east-1", config.StorageClassStandard, 5)}, 0.5 / month, 0, RateRegional},
		{"evidence of another region", record("sa-east-1", "STANDARD", 0.5),
			[]AccrualEntry{liveEntry("e", "us-west-1", config.StorageClassStandard, 1.5)}, 1, 0, RateTable},
		{"evidence of another class", record("sa-east-1", "STANDARD", 0.5),
			[]AccrualEntry{liveEntry("e", "sa-east-1", config.StorageClassGlacier, 1.5)}, 1, 0, RateTable},
		{"evidence not from the Price List", record("sa-east-1", "STANDARD", 0.5), []AccrualEntry{notLive}, 1, 0, RateTable},
		{"evidence of an adoption", record("sa-east-1", "STANDARD", 0.5), []AccrualEntry{adopted}, 1, 0, RateTable},
		{"evidence of a class the table doesn't model", record("sa-east-1", "STANDARD", 0.5), []AccrualEntry{recordedAs}, 1, 0, RateTable},
		{"evidence below the table", record("sa-east-1", "STANDARD", 0.5),
			[]AccrualEntry{liveEntry("e", "sa-east-1", config.StorageClassStandard, 0.8)}, 1, 0, RateTable},
		{"cheaper than the table", record("sa-east-1", "STANDARD", month/2), nil, 1, month, RateTable},
		{"another currency", euro, nil, 1, month, RateTable},
		{"discounted: its list cost", discounted, nil, 1, 0.5, RateTable},
		{"DEEP_ARCHIVE: the overhead's STANDARD too", record("sa-east-1", "DEEP_ARCHIVE", 0.5),
			[]AccrualEntry{liveEntry("e", "sa-east-1", config.StorageClassDeepArchive, 2)}, 2, 0, RateRegional},
		{"INTELLIGENT_TIERING: the monitoring fee too", record("sa-east-1", "INTELLIGENT_TIERING", 0.5),
			[]AccrualEntry{liveEntry("e", "sa-east-1", config.StorageClassIntelligentTiering, 2)}, 2, 0, RateRegional},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := adoptLegacy(AccrualLedger{Entries: tt.evidence}, LedgerState{Records: []CostRecord{tt.r}}, p, adoptNow)
			require.NoError(t, got.Validate())
			e := entriesByID(t, got)[AccrualID(tt.r)]
			plain := table(tt.r)
			first := cmp.Or(tt.first, tt.r.Amount().ListCost)
			assert.InDelta(t, first, firstMonthList(e), 1e-9, "its first month")
			assert.InDelta(t, tt.k*plain.Rate.List, e.Rate.List, 1e-12, "its storage rate")
			assert.InDelta(t, tt.k*plain.Rate.StandardList, e.Rate.StandardList, 1e-12, "the archive overhead's")
			assert.InDelta(t, tt.k*plain.Rate.MonitoringList, e.Rate.MonitoringList, 1e-12, "the monitoring fee")
			assert.Equal(t, tt.source, e.Rate.Source)
			if tt.k == 1 && first > firstMonthList(plain) {
				assert.InDelta(t, plain.OneTime.ListCost+first-firstMonthList(plain), e.OneTime.ListCost, 1e-9, "the rest is requests")
			}
			later := e.Start.AddDate(0, 1, 0)
			assert.InDelta(t, tt.k*plain.Cost(later, later.AddDate(0, 1, 0)).Total().ListCost,
				e.Cost(later, later.AddDate(0, 1, 0)).Total().ListCost, 1e-12, "a later month books the recurring prices alone")
		})
	}
	t.Run("under a contract", func(t *testing.T) {
		c := accrualPricer{contract: pricelist.NewContract(&config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 10}}})}
		got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{record("sa-east-1", "STANDARD", 0.5)}}, c, adoptNow)
		require.Len(t, got.Entries, 1)
		e := got.Entries[0]
		total := e.Cost(e.Start, e.Start.AddDate(0, 1, 0)).Total()
		assert.InDelta(t, 0.5, total.ListCost, 1e-9, "floored at list")
		assert.InDelta(t, 0.45, total.NetCost, 1e-9, "and the contract applies to all of it")
	})

	t.Run("carried totals", func(t *testing.T) {
		carried := CarriedTotals{Records: 2, SizeBytes: 10 * gib, Cost: 1, DiscountApplied: 0.2, First: day(2026, 3, 1), Last: day(2026, 3, 2)}
		legacy := LedgerState{Carried: map[string]CarriedTotals{"q": carried}}
		for _, tt := range []struct {
			name     string
			evidence []AccrualEntry
			k        float64
		}{
			{"no evidence", nil, 1},
			{"STANDARD priced above the table, in any region", []AccrualEntry{liveEntry("e", "eu-west-2", config.StorageClassStandard, 1.5)}, 1.5},
			{"another class isn't STANDARD", []AccrualEntry{liveEntry("e", "eu-west-2", config.StorageClassGlacier, 1.5)}, 1},
		} {
			t.Run(tt.name, func(t *testing.T) {
				got, _ := adoptLegacy(AccrualLedger{Entries: tt.evidence}, legacy, p, adoptNow)
				var c []AccrualEntry
				for _, e := range got.Entries {
					if e.Origin == AccrualCarried {
						c = append(c, e)
					}
				}
				require.Len(t, c, 1)
				assert.InDelta(t, 1.2, firstMonthList(c[0]), 1e-9, "the carried records' list cost, for the whole of them")
				assert.InDelta(t, tt.k*pricingfallback.StoragePrice(config.StorageClassStandard), c[0].Rate.List, 1e-12)
			})
		}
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
