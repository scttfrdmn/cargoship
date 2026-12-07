package cost

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// day is midnight UTC on y-m-d.
func day(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// tableRate is the fallback table's rates for class, net at netShare of list.
func tableRate(class config.StorageClass, netShare float64) AccrualRate {
	list := pricingfallback.StoragePrice(class)
	std := pricingfallback.StoragePrice(config.StorageClassStandard)
	fee := pricingfallback.IntelligentTieringMonitoringFee
	return AccrualRate{
		List: list, Net: netShare * list,
		StandardList: std, StandardNet: netShare * std,
		MonitoringList: fee, MonitoringNet: netShare * fee,
		Source: RateTable, PricedAt: day(2027, 1, 1), VerifiedOn: pricingfallback.VerifiedOn,
	}
}

// testEntry is an open entry of bytes as objects objects in class, from
// start, at the table's rates with net at 80% of list, and no minimum
// duration unless the test sets one.
func testEntry(id, project string, class config.StorageClass, bytes, objects int64, start time.Time) AccrualEntry {
	return AccrualEntry{
		ID: id, Project: project, UploadID: "u-" + id, Class: class, Region: "us-east-1",
		RawBytes: bytes, Objects: objects, Rate: tableRate(class, 0.8),
		Start: start, AccrueFrom: start, Origin: AccrualFromRecord,
	}
}

// assertAmount checks got is list at list prices and net after the contract.
func assertAmount(t *testing.T, list, net float64, got pricelist.Amount, msg string) {
	t.Helper()
	assert.InDelta(t, list, got.ListCost, 1e-12, "%s: list", msg)
	assert.InDelta(t, net, got.NetCost, 1e-12, "%s: net", msg)
	assert.InDelta(t, list-net, got.Savings, 1e-12, "%s: savings", msg)
}

// assertSameCost checks two accrual costs agree in every component.
func assertSameCost(t *testing.T, want, got AccrualCost, msg string) {
	t.Helper()
	assertAmount(t, want.Storage.ListCost, want.Storage.NetCost, got.Storage, msg+": storage")
	assertAmount(t, want.Requests.ListCost, want.Requests.NetCost, got.Requests, msg+": requests")
	assertAmount(t, want.EarlyDeletion.ListCost, want.EarlyDeletion.NetCost, got.EarlyDeletion, msg+": early deletion")
}

// TestStorageMonths: S3 bills storage by the UTC calendar month, as
// byte-hours over the hours in that month, so a day of February costs more
// than a day of March (#1472).
func TestStorageMonths(t *testing.T) {
	pst := time.FixedZone("PST", -8*3600)
	tests := []struct {
		name     string
		from, to time.Time
		want     float64
	}{
		{"empty", day(2027, 3, 1), day(2027, 3, 1), 0},
		{"reversed", day(2027, 3, 2), day(2027, 3, 1), 0},
		{"February, 28 days", day(2027, 2, 1), day(2027, 3, 1), 1},
		{"March, 31 days", day(2027, 3, 1), day(2027, 4, 1), 1},
		{"a day of February", day(2027, 2, 10), day(2027, 2, 11), 1.0 / 28},
		{"a day of March", day(2027, 3, 10), day(2027, 3, 11), 1.0 / 31},
		{"a day of a leap February", day(2028, 2, 10), day(2028, 2, 11), 1.0 / 29},
		{"mid-month to mid-month", day(2027, 1, 15), day(2027, 2, 15), 17.0/31 + 14.0/28},
		{"half a day either side of New Year", day(2026, 12, 31).Add(12 * time.Hour), day(2027, 1, 1).Add(12 * time.Hour), 0.5/31 + 0.5/31},
		{"a year", day(2027, 1, 1), day(2028, 1, 1), 12},
		{"months are UTC, whatever the zone", time.Date(2027, 1, 31, 16, 0, 0, 0, pst), time.Date(2027, 2, 28, 16, 0, 0, 0, pst), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.InDelta(t, tt.want, storageMonths(tt.from, tt.to), 1e-12)
		})
	}
}

// TestAccrualEntry_CostOverWindow: an entry accrues its storage over the
// overlap of its stored interval with the window, and its requests in the
// window that holds its start (#1472).
func TestAccrualEntry_CostOverWindow(t *testing.T) {
	list := pricingfallback.StoragePrice(config.StorageClassStandard)
	net := 0.8 * list
	newEntry := func(closeAt time.Time) AccrualEntry {
		e := testEntry("e", "p", config.StorageClassStandard, gib, 1, day(2027, 1, 15))
		e.OneTime = pricelist.NewAmount(0.01, 0.008)
		if !closeAt.IsZero() {
			e.Closes = []AccrualClose{{ID: "c", At: closeAt, Whole: true, Reason: CloseDelete}}
		}
		return e
	}
	open := newEntry(time.Time{})
	closed := newEntry(day(2027, 3, 10))

	tests := []struct {
		name     string
		e        AccrualEntry
		from, to time.Time
		months   float64
		requests bool
	}{
		{"the start month, with the upload's requests", closed, day(2027, 1, 1), day(2027, 2, 1), 17.0 / 31, true},
		{"a whole month", closed, day(2027, 2, 1), day(2027, 3, 1), 1, false},
		{"before the start", closed, day(2027, 1, 1), day(2027, 1, 15), 0, false},
		{"the month of the delete", closed, day(2027, 3, 1), day(2027, 4, 1), 9.0 / 31, false},
		{"after the delete", closed, day(2027, 4, 1), day(2027, 5, 1), 0, false},
		{"one window across it all", closed, day(2027, 1, 1), day(2028, 1, 1), 17.0/31 + 1 + 9.0/31, true},
		{"half a day", closed, day(2027, 2, 10).Add(6 * time.Hour), day(2027, 2, 10).Add(18 * time.Hour), 0.5 / 28, false},
		{"an open entry runs to the window's end", open, day(2027, 1, 1), day(2028, 1, 1), 17.0/31 + 11, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.e.Cost(tt.from, tt.to)
			assertAmount(t, tt.months*list, tt.months*net, got.Storage, "storage")
			if tt.requests {
				assertAmount(t, 0.01, 0.008, got.Requests, "requests")
			} else {
				assertAmount(t, 0, 0, got.Requests, "requests")
			}
			assertAmount(t, 0, 0, got.EarlyDeletion, "STANDARD has no minimum")
			total := got.Total()
			assertAmount(t, got.Storage.ListCost+got.Requests.ListCost, got.Storage.NetCost+got.Requests.NetCost, total, "total")
		})
	}
}

// TestAccrualEntry_PricesStoredBytesWhenMeasured: an entry accrues on a
// record's StoredBytes when it is set and on its raw SizeBytes when it isn't,
// the rule archivalRecord prices the record by (#1702). The raw size is kept.
func TestAccrualEntry_PricesStoredBytesWhenMeasured(t *testing.T) {
	list := pricingfallback.StoragePrice(config.StorageClassStandard)
	rec := func(job string, stored int64) CostRecord {
		return CostRecord{
			Timestamp: day(2027, 2, 1), Operation: "upload", Service: "s3", Region: "us-east-1",
			StorageClass: string(config.StorageClassStandard), SizeBytes: 10 * gib, SizeGB: 10,
			StoredBytes: stored, FileName: job, JobID: job, ProjectID: "p",
		}
	}
	tests := []struct {
		name   string
		r      CostRecord
		priced int64
	}{
		{"stored bytes measured", rec("u1", 2*gib), 2 * gib},
		{"stored bytes not measured", rec("u2", 0), 10 * gib},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := NewAccrualEntry(tt.r, 1, tableRate(config.StorageClassStandard, 0.8), pricelist.Amount{}, AccrualFromRecord)
			assert.Equal(t, tt.r.SizeBytes, e.RawBytes, "the raw size is kept")
			assert.Equal(t, tt.r.StoredBytes, e.StoredBytes)
			assert.Equal(t, tt.priced, e.PricedBytes())
			gb := float64(tt.priced) / float64(gib)
			assertAmount(t, gb*list, gb*0.8*list, e.Cost(day(2027, 2, 1), day(2027, 3, 1)).Storage, "a month")
		})
	}
}

// TestAccrualEntry_AMonthIsTheRecordedMonth: a calendar month of an entry's
// accrual is the month of storage the upload's record is priced at
// (EstimateArchivalCost): the minimum sizes, GLACIER's and DEEP_ARCHIVE's
// overhead at the class's and STANDARD's rates, and Intelligent-Tiering's
// monitoring fee.
func TestAccrualEntry_AMonthIsTheRecordedMonth(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	classes := []config.StorageClass{
		config.StorageClassStandard, config.StorageClassStandardIA, config.StorageClassOneZoneIA,
		config.StorageClassIntelligentTiering, config.StorageClassGlacierIR, config.StorageClassGlacier,
		config.StorageClassDeepArchive,
	}
	sizes := []struct {
		name           string
		bytes, objects int64
	}{
		{"large objects", 10 * gib, 20},
		{"small objects", 50 << 20, 1000},
		{"objects not known", 3 * gib, 0},
	}
	for _, class := range classes {
		for _, s := range sizes {
			t.Run(string(class)+"/"+s.name, func(t *testing.T) {
				est, err := m.EstimateOperationCost(ctx, "upload", float64(s.bytes)/float64(gib), s.objects, class, "us-east-1")
				require.NoError(t, err)
				want := est.StorageCostListNet.Plus(est.MonitoringCostListNet)
				require.Positive(t, want.ListCost)

				e := testEntry("e", "p", class, s.bytes, s.objects, day(2027, 2, 1))
				e.Rate = tableRate(class, 1)
				got := e.Cost(day(2027, 2, 1), day(2027, 3, 1)).Storage
				assertAmount(t, want.ListCost, want.NetCost, got, "a month")
			})
		}
	}

	// Monitoring accrues per object-month, like storage.
	e := testEntry("it", "p", config.StorageClassIntelligentTiering, 10*gib, 20, day(2027, 2, 1))
	e.Rate = AccrualRate{MonitoringList: 0.0025, MonitoringNet: 0.002}
	assertAmount(t, 0.5*0.020*0.0025, 0.5*0.020*0.002, e.Cost(day(2027, 2, 1), day(2027, 2, 15)).Storage, "half a month of monitoring")
}

// TestAccrualEntry_EarlyDeletion: a close before the class's minimum books
// the storage of [close, start+minimum) at the close, so until the minimum an
// entry costs the same whenever it is deleted (#1473's rule, AWS's bill).
func TestAccrualEntry_EarlyDeletion(t *testing.T) {
	start := day(2027, 1, 1)
	far := day(2028, 1, 1)
	share := 0.8
	gbMonth := func(class config.StorageClass, classGB, standardGB float64) float64 {
		return classGB*pricingfallback.StoragePrice(class) + standardGB*pricingfallback.StoragePrice(config.StorageClassStandard)
	}
	// One 1 GiB DEEP_ARCHIVE object: 32 KB more at the class's rate, 8 KB at STANDARD's.
	deep := gbMonth(config.StorageClassDeepArchive, 1+32768.0/(1<<30), 8192.0/(1<<30))
	ia := gbMonth(config.StorageClassStandardIA, 1, 0)
	std := gbMonth(config.StorageClassStandard, 1, 0)

	tests := []struct {
		name          string
		class         config.StorageClass
		minDays       int
		closeAt       time.Time
		month         float64 // a month of the entry, at list
		storageMonths float64
		earlyMonths   float64
	}{
		{"DEEP_ARCHIVE deleted on day 1", config.StorageClassDeepArchive, 180, day(2027, 1, 2), deep, 1.0 / 31, 5 + 29.0/30 - 1.0/31},
		{"DEEP_ARCHIVE deleted on day 30", config.StorageClassDeepArchive, 180, day(2027, 1, 31), deep, 30.0 / 31, 5 + 29.0/30 - 30.0/31},
		{"DEEP_ARCHIVE deleted on day 100", config.StorageClassDeepArchive, 180, day(2027, 4, 11), deep, 3 + 10.0/30, 2 + 29.0/30 - 10.0/30},
		{"DEEP_ARCHIVE deleted on day 179", config.StorageClassDeepArchive, 180, day(2027, 6, 29), deep, 5 + 28.0/30, 1.0 / 30},
		{"DEEP_ARCHIVE deleted after its minimum", config.StorageClassDeepArchive, 180, day(2027, 7, 20), deep, 6 + 19.0/31, 0},
		{"STANDARD_IA deleted on day 10", config.StorageClassStandardIA, 30, day(2027, 1, 11), ia, 10.0 / 31, 20.0 / 31},
		{"STANDARD has no minimum", config.StorageClassStandard, 0, day(2027, 1, 11), std, 10.0 / 31, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := testEntry("e", "p", tt.class, gib, 1, start)
			e.MinDays = tt.minDays
			e.Closes = []AccrualClose{{ID: "c", At: tt.closeAt, Whole: true, Reason: CloseDelete}}
			got := e.Cost(start, far)
			assertAmount(t, tt.storageMonths*tt.month, share*tt.storageMonths*tt.month, got.Storage, "storage")
			assertAmount(t, tt.earlyMonths*tt.month, share*tt.earlyMonths*tt.month, got.EarlyDeletion, "early deletion")
			if tt.earlyMonths > 0 {
				// The whole minimum, whenever it was deleted.
				minMonths := storageMonths(start, start.AddDate(0, 0, tt.minDays))
				assertAmount(t, minMonths*tt.month, share*minMonths*tt.month,
					got.Storage.Plus(got.EarlyDeletion), "storage and early deletion")
				// Booked at the delete: in the window that holds it, and no other.
				at := e.Cost(tt.closeAt, tt.closeAt.Add(time.Second))
				assertAmount(t, tt.earlyMonths*tt.month, share*tt.earlyMonths*tt.month, at.EarlyDeletion, "booked at the delete")
				assertAmount(t, 0, 0, e.Cost(start, tt.closeAt).EarlyDeletion, "not before it")
			}
			closedAt, closed := e.ClosedAt()
			assert.True(t, closed)
			assert.Equal(t, tt.closeAt, closedAt)
		})
	}
}

// TestAccrualEntry_PartialClose: a prune closes the fraction of the entry it
// deleted (deleted ÷ listed), books that fraction's early deletion, and
// corrects what is left to the size it measured (#1473).
func TestAccrualEntry_PartialClose(t *testing.T) {
	rate := pricingfallback.StoragePrice(config.StorageClassStandardIA)
	e := testEntry("e", "p", config.StorageClassStandardIA, 10*gib, 100, day(2027, 4, 1))
	e.MinDays = 30
	e.Closes = []AccrualClose{{
		ID: "prune", At: day(2027, 4, 11), Reason: ClosePrune,
		StoredBytes: 3 * gib, Objects: 40, RemainingBytes: 5 * gib, RemainingObjects: 60,
	}}

	tests := []struct {
		name           string
		from, to       time.Time
		storage, early float64 // GB-months at list
	}{
		{"before the prune", day(2027, 4, 1), day(2027, 4, 11), 10 * 10.0 / 30, 0},
		{"after it: what is left, as measured, and 3/8 of 10 GiB deleted early", day(2027, 4, 11), day(2027, 5, 1), 5 * 20.0 / 30, 3.75 * 20.0 / 30},
		{"the next month", day(2027, 5, 1), day(2027, 6, 1), 5, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := e.Cost(tt.from, tt.to)
			assertAmount(t, tt.storage*rate, 0.8*tt.storage*rate, got.Storage, "storage")
			assertAmount(t, tt.early*rate, 0.8*tt.early*rate, got.EarlyDeletion, "early deletion")
		})
	}
	_, closed := e.ClosedAt()
	assert.False(t, closed, "a prune leaves the rest open")

	e.Closes = append(e.Closes, AccrualClose{ID: "delete", At: day(2027, 6, 1), Whole: true, Reason: CloseDelete})
	closedAt, closed := e.ClosedAt()
	assert.True(t, closed)
	assert.Equal(t, day(2027, 6, 1), closedAt)
	assertSameCost(t, AccrualCost{}, e.Cost(day(2027, 6, 1), day(2027, 7, 1)), "after the delete")
}

// TestAccrualEntry_CloseBeforeItsStart: a delete stamped before the entry's
// start (another writer's clock) closes it at its start. It stored nothing,
// but it was uploaded, so its requests and the class's whole minimum count.
func TestAccrualEntry_CloseBeforeItsStart(t *testing.T) {
	start := day(2027, 1, 1)
	e := testEntry("e", "p", config.StorageClassStandardIA, gib, 1, start)
	e.MinDays = 30
	e.OneTime = pricelist.NewAmount(0.01, 0.008)
	e.Closes = []AccrualClose{{ID: "c", At: start.Add(-time.Minute), Whole: true, Reason: CloseDelete}}

	closedAt, closed := e.ClosedAt()
	assert.True(t, closed)
	assert.Equal(t, start, closedAt)
	got := e.Cost(day(2026, 12, 1), day(2027, 3, 1))
	rate := pricingfallback.StoragePrice(config.StorageClassStandardIA)
	assertAmount(t, 0, 0, got.Storage, "stored nothing")
	assertAmount(t, 0.01, 0.008, got.Requests, "its requests")
	assertAmount(t, 30.0/31*rate, 0.8*30.0/31*rate, got.EarlyDeletion, "the whole minimum")
}

// TestAccrualEntry_CloseThatListsNothing: a partial close that lists no
// bytes and no objects can't say what it deleted, so it closes nothing (it
// errs high), and Validate refuses it.
func TestAccrualEntry_CloseThatListsNothing(t *testing.T) {
	e := testEntry("e", "p", config.StorageClassStandard, gib, 1, day(2027, 1, 1))
	want := e.Cost(day(2027, 1, 1), day(2027, 6, 1))
	e.Closes = []AccrualClose{{ID: "c", At: day(2027, 2, 1), Reason: ClosePrune}}
	assertSameCost(t, want, e.Cost(day(2027, 1, 1), day(2027, 6, 1)), "closes nothing")
	_, closed := e.ClosedAt()
	assert.False(t, closed)
	assert.ErrorContains(t, e.Validate(), "lists nothing")
}

// TestAccrualEntry_Validate: an entry the ledger can't price, or a close it
// can't apply, is refused rather than read as zero.
func TestAccrualEntry_Validate(t *testing.T) {
	good := func() AccrualEntry {
		e := testEntry("e", "p", config.StorageClassGlacier, gib, 1, day(2027, 1, 1))
		e.MinDays = 90
		e.Closes = []AccrualClose{{ID: "c", At: day(2027, 2, 1), Whole: true, Reason: CloseDelete}}
		return e
	}
	e := good()
	require.NoError(t, e.Validate())

	tests := []struct {
		name   string
		mutate func(*AccrualEntry)
		want   string
	}{
		{"no id", func(e *AccrualEntry) { e.ID = "" }, "no id"},
		{"no start", func(e *AccrualEntry) { e.Start = time.Time{} }, "no start"},
		{"negative raw bytes", func(e *AccrualEntry) { e.RawBytes = -1 }, "negative"},
		{"negative stored bytes", func(e *AccrualEntry) { e.StoredBytes = -1 }, "negative"},
		{"negative objects", func(e *AccrualEntry) { e.Objects = -1 }, "negative"},
		{"negative minimum", func(e *AccrualEntry) { e.MinDays = -1 }, "negative"},
		{"unknown class", func(e *AccrualEntry) { e.Class = "REDUCED_REDUNDANCY" }, "storage class"},
		{"unknown origin", func(e *AccrualEntry) { e.Origin = "guess" }, "origin"},
		{"a rate that isn't a number", func(e *AccrualEntry) { e.Rate.Net = math.NaN() }, "rate"},
		{"a negative rate", func(e *AccrualEntry) { e.Rate.List = -0.01 }, "rate"},
		{"one-time cost that isn't a number", func(e *AccrualEntry) { e.OneTime.NetCost = math.Inf(1) }, "one-time"},
		{"a close with no id", func(e *AccrualEntry) { e.Closes[0].ID = "" }, "close"},
		{"a close with no time", func(e *AccrualEntry) { e.Closes[0].At = time.Time{} }, "close"},
		{"a close with negative counts", func(e *AccrualEntry) { e.Closes[0].RemainingBytes = -1 }, "close"},
		{"a close with no reason", func(e *AccrualEntry) { e.Closes[0].Reason = "" }, "close"},
		{"a partial close that lists nothing", func(e *AccrualEntry) { e.Closes[0].Whole = false }, "lists nothing"},
		{"settled from, on a close not settled", func(e *AccrualEntry) { e.Closes[0].SettledFrom = day(2027, 1, 1) }, "isn't settled"},
		{"settled from its settled accrual's end", func(e *AccrualEntry) {
			e.AccrueFrom, e.Closes[0].Settled, e.Closes[0].SettledFrom = day(2027, 3, 1), true, day(2027, 3, 1)
		}, "settled from"},
		{"settled from before its start", func(e *AccrualEntry) {
			e.AccrueFrom, e.Closes[0].Settled, e.Closes[0].SettledFrom = day(2027, 3, 1), true, day(2026, 12, 1)
		}, "settled from"},
		{"an unknown left", func(e *AccrualEntry) { e.Left = "lost" }, "unknown left"},
		{"left on an entry with no record", func(e *AccrualEntry) {
			e.Origin, e.UploadID, e.Left = AccrualCarried, CarriedForwardKey, AccrualLeftCarried
		}, "has no record"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := good()
			tt.mutate(&e)
			assert.ErrorContains(t, e.Validate(), tt.want)
		})
	}
}

// TestAccrualID: an entry's id is its legacy record's identity (recordKey),
// so the record and its entry always match: stable, the same for the same
// instant in any zone, and distinct for each class of one operation, whose
// records are a nanosecond apart.
func TestAccrualID(t *testing.T) {
	at := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	r := CostRecord{Timestamp: at, JobID: "u", FileName: "u", Cost: 1}
	id := AccrualID(r)
	assert.Len(t, id, 32)
	assert.Equal(t, id, AccrualID(r), "stable")

	other := r
	other.Cost = 2
	other.SizeBytes = 5
	assert.Equal(t, id, AccrualID(other), "the identity is job, name and time")

	zoned := r
	zoned.Timestamp = at.In(time.FixedZone("PST", -8*3600))
	assert.Equal(t, id, AccrualID(zoned), "the same instant in another zone")

	next := r
	next.Timestamp = at.Add(time.Nanosecond)
	assert.NotEqual(t, id, AccrualID(next), "the next class of the operation")
	renamed := r
	renamed.JobID = "v"
	assert.NotEqual(t, id, AccrualID(renamed))
}

// TestNewAccrualEntry: what an entry takes from its legacy record.
func TestNewAccrualEntry(t *testing.T) {
	pst := time.FixedZone("PST", -8*3600)
	rate := tableRate(config.StorageClassDeepArchive, 0.8)
	oneTime := pricelist.NewAmount(0.05, 0.04)
	tests := []struct {
		name      string
		r         CostRecord
		class     config.StorageClass
		raw       int64
		upload    string
		minDays   int
		wantStart time.Time
	}{
		{
			name:  "a DEEP_ARCHIVE record",
			r:     CostRecord{Timestamp: day(2027, 1, 1), StorageClass: "DEEP_ARCHIVE", SizeBytes: 7, JobID: "j", FileName: "f", ProjectID: "p", Region: "eu-west-1"},
			class: config.StorageClassDeepArchive, raw: 7, upload: "j", minDays: 180, wantStart: day(2027, 1, 1),
		},
		{
			name:  "no class is STANDARD",
			r:     CostRecord{Timestamp: day(2027, 1, 1), SizeBytes: 7, JobID: "j", ProjectID: "p"},
			class: config.StorageClassStandard, raw: 7, upload: "j", minDays: 0, wantStart: day(2027, 1, 1),
		},
		{
			name:  "a size only in GB, no job, a local time",
			r:     CostRecord{Timestamp: time.Date(2026, 12, 31, 20, 0, 0, 0, pst), StorageClass: "GLACIER", SizeGB: 2.5, FileName: "f", ProjectID: "p"},
			class: config.StorageClassGlacier, raw: 5 * gib / 2, upload: "f", minDays: 90, wantStart: time.Date(2027, 1, 1, 4, 0, 0, 0, time.UTC),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := NewAccrualEntry(tt.r, 3, rate, oneTime, AccrualAdopted)
			assert.Equal(t, AccrualID(tt.r), e.ID)
			assert.Equal(t, tt.r.ProjectID, e.Project)
			assert.Equal(t, tt.upload, e.UploadID)
			assert.Equal(t, tt.class, e.Class)
			assert.Equal(t, tt.r.Region, e.Region)
			assert.Equal(t, tt.raw, e.RawBytes)
			assert.Equal(t, int64(3), e.Objects)
			assert.Equal(t, rate, e.Rate)
			assert.Equal(t, oneTime, e.OneTime)
			assert.Equal(t, tt.minDays, e.MinDays)
			assert.Equal(t, tt.wantStart, e.Start)
			assert.Equal(t, time.UTC, e.Start.Location())
			assert.Equal(t, e.Start, e.AccrueFrom)
			assert.Equal(t, AccrualAdopted, e.Origin)
			assert.Empty(t, e.Location, "a record doesn't say where its data is")
			require.NoError(t, e.Validate())
		})
	}
}

// TestSettlementBoundary: accrual settles up to the UTC month start a full
// month before now's month (#1472, P10).
func TestSettlementBoundary(t *testing.T) {
	pst := time.FixedZone("PST", -8*3600)
	tests := []struct {
		now, want time.Time
	}{
		{day(2027, 4, 15).Add(9 * time.Hour), day(2027, 3, 1)},
		{day(2027, 1, 1), day(2026, 12, 1)},
		{day(2027, 4, 1).Add(-time.Second), day(2027, 2, 1)},
		{time.Date(2027, 3, 31, 20, 0, 0, 0, pst), day(2027, 3, 1)}, // 04:00 on April 1 UTC
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, SettlementBoundary(tt.now), "now %s", tt.now)
	}
}

// settleLedger is a ledger of two projects: an open entry, an entry deleted
// before its minimum and before the boundary, an entry started after the
// boundary, and an entry deleted after the boundary.
func settleLedger() AccrualLedger {
	e1 := testEntry("e1", "p", config.StorageClassStandard, gib, 1, day(2027, 1, 10).Add(12*time.Hour))
	e1.OneTime = pricelist.NewAmount(0.01, 0.008)
	e2 := testEntry("e2", "p", config.StorageClassDeepArchive, 4*gib, 10, day(2027, 1, 5))
	e2.MinDays = 180
	e2.OneTime = pricelist.NewAmount(0.03, 0.024)
	e2.Closes = []AccrualClose{{ID: "c2", At: day(2027, 2, 5).Add(6 * time.Hour), Whole: true, Reason: CloseDelete}}
	e3 := testEntry("e3", "q", config.StorageClassStandard, 2*gib, 4, day(2027, 3, 15))
	e3.OneTime = pricelist.NewAmount(0.02, 0.016)
	e4 := testEntry("e4", "q", config.StorageClassGlacierIR, gib, 2, day(2027, 2, 1))
	e4.MinDays = 90
	e4.Closes = []AccrualClose{{ID: "c4", At: day(2027, 3, 20), Whole: true, Reason: CloseDelete}}
	return AccrualLedger{Entries: []AccrualEntry{e1, e2, e3, e4}}
}

// TestAccrualLedger_Settle: settlement folds the accrued past into each
// project's daily digest without changing any window's total, never drops an
// open entry, drops a closed one only once all of it is settled, and is a
// pure, idempotent function of the ledger and the boundary (#1472).
func TestAccrualLedger_Settle(t *testing.T) {
	boundary := SettlementBoundary(day(2027, 4, 15).Add(9 * time.Hour))
	require.Equal(t, day(2027, 3, 1), boundary)

	l := settleLedger()
	settled := mustSettle(t, l, boundary)
	assert.Equal(t, settleLedger(), l, "Settle doesn't change its receiver")

	windows := [][2]time.Time{
		{day(2027, 1, 1), day(2027, 2, 1)},
		{day(2027, 1, 10), day(2027, 1, 20)},
		{day(2027, 2, 1), day(2027, 3, 1)},
		{day(2027, 2, 5), day(2027, 2, 6)},
		{day(2027, 3, 1), day(2027, 4, 1)},
		{day(2026, 1, 1), day(2028, 1, 1)},
	}
	for _, w := range windows {
		for _, p := range []string{"p", "q"} {
			assertSameCost(t, l.ProjectCost(p, w[0], w[1]), settled.ProjectCost(p, w[0], w[1]), p+" "+w[0].Format(time.DateOnly))
		}
		assertSameCost(t, l.TotalCost(w[0], w[1]), settled.TotalCost(w[0], w[1]), "total "+w[0].Format(time.DateOnly))
	}
	all := l.TotalCost(day(2026, 1, 1), day(2028, 1, 1))
	assert.Positive(t, all.Storage.ListCost)
	assert.Positive(t, all.Requests.ListCost)
	assert.Positive(t, all.EarlyDeletion.ListCost)
	sum := l.ProjectCost("p", day(2026, 1, 1), day(2028, 1, 1)).Total().Plus(l.ProjectCost("q", day(2026, 1, 1), day(2028, 1, 1)).Total())
	assertAmount(t, sum.ListCost, sum.NetCost, all.Total(), "the total is the projects'")

	ids := make([]string, 0, len(settled.Entries))
	byID := map[string]AccrualEntry{}
	for _, e := range settled.Entries {
		ids = append(ids, e.ID)
		byID[e.ID] = e
	}
	assert.Equal(t, []string{"e1", "e3", "e4"}, ids, "the deleted, settled entry is dropped; the open one never is")
	assert.Equal(t, boundary, byID["e1"].AccrueFrom)
	assert.Equal(t, boundary, byID["e4"].AccrueFrom, "deleted after the boundary: kept")
	assert.Equal(t, day(2027, 3, 15), byID["e3"].AccrueFrom, "started after the boundary: untouched")

	p, q := settled.Digests["p"], settled.Digests["q"]
	assert.Equal(t, boundary, p.SettledThrough)
	assert.Equal(t, boundary, q.SettledThrough)
	require.Len(t, p.Dropped, 1, "a dropped entry is remembered, so it isn't adopted again")
	assert.Equal(t, "e2", p.Dropped[0].ID)
	assert.Empty(t, q.Dropped)
	assert.Positive(t, p.Days["2027-02-05"].EarlyDeletion.ListCost, "the early deletion is in the digest, on its day")
	require.NoError(t, p.Validate())
	require.NoError(t, q.Validate())

	assert.Equal(t, settled, mustSettle(t, settled, boundary), "idempotent")

	stepped := mustSettle(t, mustSettle(t, settleLedger(), day(2027, 2, 1)), boundary)
	assert.Equal(t, settled.Entries, stepped.Entries, "settling in steps")
	for _, w := range windows {
		assertSameCost(t, settled.TotalCost(w[0], w[1]), stepped.TotalCost(w[0], w[1]), "stepped "+w[0].Format(time.DateOnly))
	}
	assert.Equal(t, settled.Digests["p"].Dropped, stepped.Digests["p"].Dropped)
}

// TestAccrualDigest_Validate: a digest day the ledger can't place, or one
// after what the digest says it settled, is refused.
func TestAccrualDigest_Validate(t *testing.T) {
	ok := AccrualDigest{SettledThrough: day(2027, 3, 1), Days: map[string]AccrualCost{"2027-02-28": {}}}
	require.NoError(t, ok.Validate())

	bad := ok
	bad.Days = map[string]AccrualCost{"28 Feb 2027": {}}
	assert.ErrorContains(t, bad.Validate(), "day")

	late := ok
	late.Days = map[string]AccrualCost{"2027-03-01": {}}
	assert.ErrorContains(t, late.Validate(), "settled")

	nan := ok
	nan.Days = map[string]AccrualCost{"2027-02-01": {Storage: pricelist.Amount{ListCost: math.NaN()}}}
	assert.ErrorContains(t, nan.Validate(), "number")
}

// TestAccrualEntry_JSONRoundTrip: an entry and a digest survive the store's
// encoding, and a digest day keeps only the components it has.
func TestAccrualEntry_JSONRoundTrip(t *testing.T) {
	e := testEntry("e", "p", config.StorageClassGlacier, 10*gib, 7, day(2027, 1, 1))
	e.StoredBytes = 6 * gib
	e.Location = "s3://b/p"
	e.MinDays = 90
	e.OneTime = pricelist.NewAmount(0.2, 0.16)
	e.Rate.Discounts = []string{"edp"}
	e.Closes = []AccrualClose{{ID: "c", At: day(2027, 2, 1), StoredBytes: 1, Objects: 1, RemainingBytes: 2, RemainingObjects: 3, Reason: ClosePrune, By: "w1"}}
	data, err := json.Marshal(e)
	require.NoError(t, err)
	var back AccrualEntry
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, e, back)

	d := AccrualDigest{SettledThrough: day(2027, 3, 1), Days: map[string]AccrualCost{
		"2027-02-01": {Storage: pricelist.NewAmount(1, 0.8)},
	}}
	data, err = json.Marshal(d)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "early_deletion")
	var dback AccrualDigest
	require.NoError(t, json.Unmarshal(data, &dback))
	assert.Equal(t, d, dback)
}
