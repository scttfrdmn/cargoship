package cost

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// stagingRecord is a #1391 record: an upload of size GiB to DEEP_ARCHIVE in
// region, which live pricing from v0.14.0 through v0.48.0 charged at Deep
// Archive's staging rate, $0.021 a GB-month, 21 times the class's.
func stagingRecord(region string, size int64) CostRecord {
	r := legacyRecord("staged", "p", "DEEP_ARCHIVE", size*gib, day(2027, 2, 1))
	r.Region = region
	r.Cost = float64(size) * 0.021
	r.OriginalCost = r.Cost
	return r
}

// atTableScale is r's entry at the table's prices, its storage scaled by
// storage and STANDARD's for the archive overhead by standard.
func atTableScale(p accrualPricer, r CostRecord, storage, standard float64) AccrualEntry {
	e := NewAccrualEntry(r, 0, AccrualRate{}, pricelist.Amount{}, AccrualAdopted)
	p.price(&e, scale{storage: storage, standard: standard, monitoring: 1, requests: 1}, adoptNow)
	return e
}

// TestAdoptLegacy_AStagingPricedRecordOutsideUSEast1 pins #2266: with no
// AWS Price List price for its region, adoption scaled every price of a
// record outside us-east-1 by k, the record's cost over the table's. A #1391
// record's k is up to about 21 (12.7 here, with the table's first month's
// per-object overhead and requests), so its entry accrued that many times
// DEEP_ARCHIVE's rate every month, in every window, for as long as it was
// stored. Its monthly prices are now no more than its class's dearest
// regional rate (maxRegionalPremium), and the rest of its cost is booked
// once, at its upload, as the us-east-1 path books it.
func TestAdoptLegacy_AStagingPricedRecordOutsideUSEast1(t *testing.T) {
	none := func(config.StorageClass, string) (float64, liveAnswer) { return 0, liveNone }
	p := accrualPricer{contract: pricelist.NewContract(nil), live: none}
	r := stagingRecord("eu-west-1", 100)
	plain := atTableScale(p, r, 1, 1)
	recorded := recordedList(r)
	require.Greater(t, recorded/firstMonthList(plain), 3*maxRegionalPremium(config.StorageClassDeepArchive),
		"priced at the staging rate: k is many times any region's premium")

	got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: []CostRecord{r}}, p, adoptNow)
	require.NoError(t, got.Validate())
	e := entriesByID(t, got)[AccrualID(r)]

	// A month after the first: DEEP_ARCHIVE's table rate at its dearest
	// region's premium, and the overhead at STANDARD's.
	want := atTableScale(p, r, maxRegionalPremium(config.StorageClassDeepArchive), maxRegionalPremium(config.StorageClassStandard))
	later := e.Start.AddDate(0, 1, 0)
	month := e.Cost(later, later.AddDate(0, 1, 0)).Total()
	assert.InDelta(t, want.Cost(later, later.AddDate(0, 1, 0)).Storage.ListCost, month.ListCost, 1e-12,
		"a later month: the table's rate × the region's bound, not × k")
	assert.InDelta(t, maxRegionalPremium(config.StorageClassDeepArchive)*plain.Rate.List, e.Rate.List, 1e-15, "its storage rate")
	assert.Equal(t, RateRegional, e.Rate.Source)

	// The record's cost is booked once: its first month, and no more after.
	assert.InDelta(t, recorded, firstMonthList(e), 1e-9, "its first month is the record's")
	year := e.Cost(e.Start, e.Start.AddDate(1, 0, 0)).Total().ListCost
	assert.InDelta(t, recorded-want.monthly(want.PricedBytes(), want.Objects).ListCost+12*want.monthly(want.PricedBytes(), want.Objects).ListCost,
		year, 1e-9, "a year: the record's cost once, then eleven months at the bounded rate")
	assert.Less(t, month.ListCost, recorded/3, "a later month isn't the record's cost again")
}

// TestManager_WarnsOfARecordPricedAtItsRegionsBound pins #2266's loud half:
// a save that adopts a record it can't price for its region (here the
// Price List is off) says so, and what it does instead, rather than accrue
// it silently. The entry is then stored, so a later save doesn't adopt it,
// or warn, again.
func TestManager_WarnsOfARecordPricedAtItsRegionsBound(t *testing.T) {
	ctx := context.Background()
	store, _ := localTestStore(t)
	writeLegacyStore(t, store, LedgerState{Records: []CostRecord{stagingRecord("eu-west-1", 100)}})
	var log bytes.Buffer
	m := testManager(t, store, &log)
	usage := []ClassUsage{{StorageClass: config.StorageClassStandard, SizeBytes: gib, StoredBytes: gib, Objects: 1, Location: "s3://b/p"}}
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "u1", usage, "us-east-1", "u1", "p", nil))
	const warning = "no AWS Price List price for their region"
	assert.Equal(t, 1, strings.Count(log.String(), warning), log.String())
	assert.Contains(t, log.String(), "booked once")
	assert.Contains(t, log.String(), "×3.56 the table's for DEEP_ARCHIVE")

	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "u2", usage, "us-east-1", "u2", "p", nil))
	assert.Equal(t, 1, strings.Count(log.String(), warning), "adopted once")

	// A record in us-east-1, whose prices the table holds, isn't warned of.
	store, _ = localTestStore(t)
	writeLegacyStore(t, store, LedgerState{Records: []CostRecord{stagingRecord("us-east-1", 100)}})
	log.Reset()
	m = testManager(t, store, &log)
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "u1", usage, "us-east-1", "u1", "p", nil))
	assert.NotContains(t, log.String(), warning)
}
