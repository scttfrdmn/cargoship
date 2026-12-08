package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// `budget reconcile` re-prices an entry whose data didn't change when the
// price at its snapshot differs from the rate in force (#1883), from the
// snapshot on, as a re-pricing of the entry (design B).

// repricer prices every entry at its class's table rates, net at 80%,
// times k, from the Price List, as accrualPricer.repricing would.
func repricer(k float64) func(*AccrualEntry, time.Time) (AccrualRate, string) {
	return func(e *AccrualEntry, at time.Time) (AccrualRate, string) {
		return scaledRate(tableRate(e.Class, 0.8), k, at), ""
	}
}

// unpriced prices no entry, saying why.
func unpriced(why string) func(*AccrualEntry, time.Time) (AccrualRate, string) {
	return func(*AccrualEntry, time.Time) (AccrualRate, string) { return AccrualRate{}, why }
}

// planPriced plans req (at reconcileAt when it names no time) against l,
// re-pricing with price.
func planPriced(t *testing.T, l AccrualLedger, req ReconcileRequest, price func(*AccrualEntry, time.Time) (AccrualRate, string)) (AccrualLedger, ReconcileReport) {
	t.Helper()
	if req.At.IsZero() {
		req.At = reconcileAt
	}
	out, rep, err := planReconcile(l, req, testOpen, price)
	require.NoError(t, err)
	return out, rep
}

// listedAs is a reconcile of testLocation, where each upload stores data.
func listedAs(uploads map[string]map[string]ListedClass) ReconcileRequest {
	ls := map[string]ListedUpload{}
	for id, data := range uploads {
		ls[id] = storedUpload(data)
	}
	return ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, ls)}}
}

// G9: TestReconcile_RepricesAnUnchangedEntryWhenItsPriceChanged: at an
// unchanged price an entry whose data didn't change is unchanged, and no
// re-pricing is written; at a new one it is re-priced at the snapshot, its
// past left as it was; a later reconcile at that price adds none, one at
// another price a second, and one at or before the last re-pricing's
// snapshot none.
func TestReconcile_RepricesAnUnchangedEntryWhenItsPriceChanged(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	req := listedAs(map[string]map[string]ListedClass{"up-a": dataIn("GLACIER_IR", 10*gib, 10)})
	l := AccrualLedger{Entries: []AccrualEntry{e}}

	out, rep := planPriced(t, l, req, repricer(1))
	assert.Empty(t, rep.Changes, "the same price")
	assert.Equal(t, 1, rep.Unchanged)
	assert.Empty(t, rep.NotRepriced)
	assert.Empty(t, entryByID(t, out, e.ID).Repricings)

	out, rep = planPriced(t, l, req, repricer(1.5))
	require.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
	assert.Zero(t, rep.Unchanged)
	c := rep.Changes[0]
	got := entryByID(t, out, e.ID)
	require.Len(t, got.Repricings, 1)
	assert.Equal(t, reconcileAt, got.Repricings[0].At)
	assert.Equal(t, c.RepricingID, got.Repricings[0].ID)
	require.NotNil(t, c.FromRate)
	require.NotNil(t, c.Rate)
	assert.Equal(t, e.Rate, *c.FromRate)
	assert.Equal(t, got.Repricings[0].Rate, *c.Rate)
	assert.InDelta(t, 1.5*e.Rate.Net, c.Rate.Net, 1e-15)
	assert.Equal(t, RateLive, c.Rate.Source)
	assert.Equal(t, []int64{10 * gib, 10, 10 * gib, 10}, []int64{c.FromBytes, c.FromObjects, c.ToBytes, c.ToObjects})
	assert.Zero(t, c.EarlyDeletion)
	assert.Empty(t, got.Closes, "a re-price closes nothing")
	assert.Equal(t, e.Rate, got.Rate, "the rate recorded stays")
	assertSameCost(t, e.Cost(e.Start, reconcileAt), got.Cost(e.Start, reconcileAt), "its past")

	req.At = reconcileAt.Add(24 * time.Hour)
	_, rep = planPriced(t, out, req, repricer(1.5))
	assert.Empty(t, rep.Changes, "a later reconcile at the price in force")
	assert.Equal(t, 1, rep.Unchanged)

	req.At = reconcileAt.Add(48 * time.Hour)
	third, rep := planPriced(t, out, req, repricer(2))
	require.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
	assert.Equal(t, got.Repricings[0].Rate, *rep.Changes[0].FromRate, "from the rate in force")
	assert.Len(t, entryByID(t, third, e.ID).Repricings, 2)

	for _, at := range []time.Time{reconcileAt, reconcileAt.Add(-time.Hour)} {
		req.At = at
		_, rep = planPriced(t, out, req, repricer(2))
		assert.Empty(t, rep.Changes, "a snapshot at or before the re-pricing, %s", at)
	}
}

// G11: TestReconcile_MeasuresARawBasisEntryBeforeRepricingIt: an entry on
// its raw size is corrected to the size listed, not re-priced, in one run;
// a later run re-prices it, measured. One whose raw size is the size listed
// (a direct upload stores its files as they are) has nothing to correct,
// and is re-priced in the one run.
func TestReconcile_MeasuresARawBasisEntryBeforeRepricingIt(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 0, 10)
	req := listedAs(map[string]map[string]ListedClass{"up-a": dataIn("GLACIER_IR", 8*gib, 10)})
	out, rep := planPriced(t, AccrualLedger{Entries: []AccrualEntry{e}}, req, repricer(1.5))
	assert.Equal(t, []ReconcileCode{ReconcileResized}, codesOf(rep))
	assert.Empty(t, entryByID(t, out, e.ID).Repricings)

	req.At = reconcileAt.Add(24 * time.Hour)
	out, rep = planPriced(t, out, req, repricer(1.5))
	assert.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
	assert.Len(t, entryByID(t, out, e.ID).Repricings, 1)

	same := locatedEntry("b", "p", config.StorageClassGlacierIR, 10*gib, 0, 10)
	require.False(t, same.measured())
	req = listedAs(map[string]map[string]ListedClass{"up-b": dataIn("GLACIER_IR", 10*gib, 10)})
	out, rep = planPriced(t, AccrualLedger{Entries: []AccrualEntry{same}}, req, repricer(1.5))
	assert.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep), "a raw size the listing agrees with")
	assert.Len(t, entryByID(t, out, same.ID).Repricings, 1)
}

// G12: TestReconcile_NeverRepricesAProvisionalOrCarriedEntry: a
// provisional adoption, which a save re-prices from its start, and a
// carried entry, which stands for no upload, aren't re-priced; an entry
// beside them is.
func TestReconcile_NeverRepricesAProvisionalOrCarriedEntry(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	prov := locatedEntry("b", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	prov.Origin, prov.Provisional = AccrualAdopted, &AccrualProvisional{RecordedList: 0.1}
	carried := testEntry("c", "p", config.StorageClassStandard, gib, 1, recordedAt)
	carried.Origin, carried.UploadID = AccrualCarried, CarriedForwardKey
	req := listedAs(map[string]map[string]ListedClass{
		"up-a": dataIn("GLACIER_IR", 10*gib, 10), "up-b": dataIn("GLACIER_IR", 10*gib, 10),
	})
	out, rep := planPriced(t, AccrualLedger{Entries: []AccrualEntry{a, prov, carried}}, req, repricer(1.5))
	require.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
	assert.Equal(t, a.ID, rep.Changes[0].EntryID)
	assert.Equal(t, 1, rep.Unchanged, "the provisional adoption")
	assert.Empty(t, rep.NotRepriced)
	assert.Empty(t, entryByID(t, out, prov.ID).Repricings)
	assert.Empty(t, entryByID(t, out, carried.ID).Repricings)
}

// G13 (the plan's half): TestReconcile_DoesntRepriceOnTheFallbackTable: an
// entry only the fallback table could price at the snapshot isn't
// re-priced, and the report says so, and why; it is unchanged.
func TestReconcile_DoesntRepriceOnTheFallbackTable(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	req := listedAs(map[string]map[string]ListedClass{"up-a": dataIn("GLACIER_IR", 10*gib, 10)})
	const why = "the AWS Price List didn't answer for GLACIER_IR in us-east-1"
	out, rep := planPriced(t, AccrualLedger{Entries: []AccrualEntry{e}}, req, unpriced(why))
	assert.Empty(t, rep.Changes)
	assert.Equal(t, 1, rep.Unchanged)
	require.Len(t, rep.NotRepriced, 1)
	s := rep.NotRepriced[0]
	assert.Equal(t, ReconcileFallbackPrice, s.Code)
	assert.Equal(t, []string{e.ID, "up-a", "p", testLocation, "GLACIER_IR"}, []string{s.EntryID, s.UploadID, s.Project, s.Location, s.Class})
	assert.Contains(t, s.Reason, why)
	assert.Empty(t, entryByID(t, out, e.ID).Repricings)
	assert.Empty(t, rep.Skipped, "it is reconciled; only its price isn't")
}

// G5: TestReconcile_AClassChangeAfterARepriceBooksAtTheNewRate: a lifecycle
// transition after a re-price is still a close and an entry: the close
// books the rest of the minimum, at the re-priced rate, and the new entry
// has its class's own minimum from the snapshot, at its own price.
func TestReconcile_AClassChangeAfterARepriceBooksAtTheNewRate(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	req := listedAs(map[string]map[string]ListedClass{"up-a": dataIn("GLACIER_IR", 10*gib, 10)})
	out, rep := planPriced(t, AccrualLedger{Entries: []AccrualEntry{e}}, req, repricer(1.5))
	require.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
	rate := *rep.Changes[0].Rate

	moved := listedAs(map[string]map[string]ListedClass{"up-a": dataIn("GLACIER", 10*gib, 10)})
	moved.At = reconcileAt.Add(24 * time.Hour)
	out, rep = planPriced(t, out, moved, repricer(1.5))
	require.Equal(t, []ReconcileCode{ReconcileClassClosed, ReconcileClassOpened}, codesOf(rep))
	early := monthAt(e, rate, 10*gib, 10).Times(storageMonths(moved.At, e.minimumEnd()))
	assertAmount(t, early.ListCost, early.NetCost, rep.Changes[0].EarlyDeletion, "the rest of GLACIER_IR's minimum, at the re-priced rate")
	opened := entryByID(t, out, rep.Changes[1].EntryID)
	assert.Equal(t, moved.At, opened.Start)
	assert.Equal(t, 90, opened.MinDays)
	assert.Empty(t, opened.Repricings)
}

// TestReconcile_AnAdoptionAtItsPriceIsntRepriced: an adoption priced from
// the Price List, by its ratio to the table's price (liveScale), and
// measured since, isn't re-priced at the price it was adopted at, which
// float rounding may leave a hair off the rate a re-price composes
// (repricedLike); it is at another price.
func TestReconcile_AnAdoptionAtItsPriceIsntRepriced(t *testing.T) {
	// live is the Price List's prices for sa-east-1, times k.
	live := func(price, k float64) func(config.StorageClass, string) (float64, liveAnswer) {
		return func(class config.StorageClass, _ string) (float64, liveAnswer) {
			if class == config.StorageClassStandard {
				return 0.0405 * k, livePriced
			}
			return price * k, livePriced
		}
	}
	for _, tc := range []struct {
		name  string
		class config.StorageClass
		price float64
		off   bool // the adoption's storage price isn't price exactly
	}{
		{"STANDARD", config.StorageClassStandard, 0.0405, false},
		{"STANDARD_IA", config.StorageClassStandardIA, 0.0221, false},
		{"GLACIER_IR", config.StorageClassGlacierIR, 0.0076, false},
		{"GLACIER", config.StorageClassGlacier, 0.0071, false},
		{"DEEP_ARCHIVE", config.StorageClassDeepArchive, 0.0018, false},
		{"INTELLIGENT_TIERING", config.StorageClassIntelligentTiering, 0.0405, false},
		// Prices whose ratio to the table's, times the table's, isn't the
		// price itself in float64: the adoption is a hair off.
		{"STANDARD_IA an ulp off", config.StorageClassStandardIA, 0.02503, true},
		{"GLACIER_IR an ulp off", config.StorageClassGlacierIR, 0.0065, true},
		{"GLACIER an ulp off", config.StorageClassGlacier, 0.0073, true},
		{"DEEP_ARCHIVE an ulp off", config.StorageClassDeepArchive, 0.00166, true},
	} {
		class, price := tc.class, tc.price
		t.Run(tc.name, func(t *testing.T) {
			p := accrualPricer{contract: pricelist.NewContract(&edp), live: live(price, 1)}
			r := legacyRecord("old", "p", string(class), 10*gib, recordedAt)
			r.Region = "sa-east-1"
			e := p.adoptedEntry(r, premiums{}, recordedAt)
			require.Equal(t, RateLive, e.Rate.Source)
			if tc.off {
				require.NotEqual(t, price, e.Rate.List, "the case's premise: the adoption is a hair off the price")
				require.InEpsilon(t, price, e.Rate.List, 1e-12)
			}
			e.Location, e.StoredBytes, e.Objects = testLocation, 10*gib, 10
			req := listedAs(map[string]map[string]ListedClass{e.UploadID: dataIn(string(class), 10*gib, 10)})
			_, rep := planPriced(t, AccrualLedger{Entries: []AccrualEntry{e}}, req, p.repricing)
			assert.Empty(t, rep.Changes, "at the price it was adopted at")
			assert.Equal(t, 1, rep.Unchanged)

			p.live = live(price, 1.1)
			_, rep = planPriced(t, AccrualLedger{Entries: []AccrualEntry{e}}, req, p.repricing)
			assert.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
		})
	}
}

// #1962 review, decision 2: Intelligent-Tiering's monitoring fee is the
// table's, not the Price List's, so a change of it alone doesn't re-price an
// entry, which would be labelled live. One re-priced for its storage price
// takes the fee in force then, as a new upload's entry does.
func TestReconcile_DoesntRepriceOnTheMonitoringFeeAlone(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassIntelligentTiering, 10*gib, 10*gib, 10)
	require.Positive(t, e.Rate.MonitoringNet)
	req := listedAs(map[string]map[string]ListedClass{"up-a": dataIn("INTELLIGENT_TIERING", 10*gib, 10)})
	l := AccrualLedger{Entries: []AccrualEntry{e}}
	// priced is e's rate with its storage k and its fee m times as much.
	priced := func(k, m float64) func(*AccrualEntry, time.Time) (AccrualRate, string) {
		return func(x *AccrualEntry, at time.Time) (AccrualRate, string) {
			r := scaledRate(x.Rate, k, at)
			r.MonitoringList, r.MonitoringNet = m*x.Rate.MonitoringList, m*x.Rate.MonitoringNet
			return r, ""
		}
	}

	out, rep := planPriced(t, l, req, priced(1, 2))
	assert.Empty(t, rep.Changes, "the fee alone")
	assert.Equal(t, 1, rep.Unchanged)
	assert.Empty(t, entryByID(t, out, e.ID).Repricings)

	out, rep = planPriced(t, l, req, priced(1.5, 2))
	require.Equal(t, []ReconcileCode{ReconcileRepriced}, codesOf(rep))
	got := entryByID(t, out, e.ID)
	require.Len(t, got.Repricings, 1)
	assert.InDelta(t, 2*e.Rate.MonitoringNet, got.Repricings[0].Rate.MonitoringNet, 1e-15, "the fee in force, with the storage")
	assert.Equal(t, "the AWS Price List prices it otherwise; it accrues at it from the snapshot on", rep.Changes[0].Detail)
}

// TestReconcile_RepricesACohortKeepingItsRange: a balance's cohort entry
// whose data didn't change is re-priced as the upload's own entry is, by a
// re-pricing of the entry, so its range is kept: the next reconcile still
// divides the listing by cohort (no shared_class), and at that price finds
// nothing to change. Its minimum still counts from the balance.
func TestReconcile_RepricesACohortKeepingItsRange(t *testing.T) {
	primary, w := primaryOf()
	at := recordedAt.AddDate(0, 0, 10)
	l, w := balanced(t, AccrualLedger{Entries: []AccrualEntry{primary}}, w,
		balanceRun{at: at, from: 500, sizes: []int64{600, 400}, vacate: []string{"shard-0/chunk-1.tar.zst"}})
	r := ChunkRange{From: 500, To: 501}
	cohort := cohortOfRange(t, l, r)
	req := ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": w.listed()})}}

	out, rep := planPriced(t, l, req, repricer(1.5))
	require.Equal(t, []ReconcileCode{ReconcileRepriced, ReconcileRepriced}, codesOf(rep), "the upload's own entry, and the cohort")
	assert.Empty(t, rep.Skipped)
	assert.Empty(t, rep.NotRepriced)
	assert.Len(t, out.Entries, len(l.Entries), "nothing opened or closed")
	got := entryByID(t, out, cohort.ID)
	require.NotNil(t, got.Chunks)
	assert.Equal(t, r, *got.Chunks, "its range is kept")
	require.Len(t, got.Repricings, 1)
	assert.Equal(t, reconcileAt, got.Repricings[0].At)
	assert.Empty(t, got.Closes)
	assert.Equal(t, cohort.Start, got.Start, "its minimum counts from the balance")
	assert.Equal(t, cohort.minimumEnd(), got.minimumEnd())

	req.At = reconcileAt.Add(24 * time.Hour)
	_, rep = planPriced(t, out, req, repricer(1.5))
	assert.Empty(t, rep.Changes, "at that price, nothing")
	assert.Empty(t, rep.Skipped, "no shared_class")
	assert.Equal(t, 2, rep.Unchanged)
}
