package cost

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// sizesOf is n objects of size bytes each.
func sizesOf(n int, size int64) []int64 {
	s := make([]int64, n)
	for i := range s {
		s[i] = size
	}
	return s
}

// sumOf is the total of sizes.
func sumOf(sizes []int64) int64 {
	var b int64
	for _, s := range sizes {
		b += s
	}
	return b
}

// s3Month is a month of objects of sizes in e's class at e's rate, as S3
// bills each object: STANDARD_IA, ONEZONE_IA and GLACIER_IR at least 128 KB,
// and INTELLIGENT_TIERING's monitoring fee on each of 128 KB or more.
func s3Month(e AccrualEntry, sizes []int64) (list, net float64) {
	var billed, monitored int64
	for _, s := range sizes {
		billed += s
		if pricingfallback.MinBillableObjectBytes(e.Class) == 128*1024 {
			billed += max(128*1024-s, 0)
		}
		if s >= 128*1024 {
			monitored++
		}
	}
	gb := float64(billed) / (1 << 30)
	list, net = gb*e.Rate.List, gb*e.Rate.Net
	if e.Class == config.StorageClassIntelligentTiering {
		list += float64(monitored) / 1000 * e.Rate.MonitoringList
		net += float64(monitored) / 1000 * e.Rate.MonitoringNet
	}
	return list, net
}

// smallEntry is an entry of objects of sizes in class, recorded with its
// small objects (#2198).
func smallEntry(class config.StorageClass, sizes []int64, start time.Time) AccrualEntry {
	e := minEntry("small", "p", class, sumOf(sizes), int64(len(sizes)), start)
	s := pricingfallback.SmallObjectsOf(sizes...)
	e.Small = &s
	return e
}

// TestAccrualEntry_BillsEachObjectAtTheClassMinimum pins #2198: an entry
// that records its objects under 128 KB bills each object at the class's
// minimum, and INTELLIGENT_TIERING's fee on each of its objects of 128 KB or
// more, as S3 does. Applied to the average size, the minimum billed a mix of
// small and large objects low, and the fee erred either way.
func TestAccrualEntry_BillsEachObjectAtTheClassMinimum(t *testing.T) {
	mixes := map[string][]int64{
		"1 KB and 200 KB":         {1024, 200 * 1024},
		"900 × 4 KB, 100 × 5 MB":  append(sizesOf(900, 4*1024), sizesOf(100, 5<<20)...),
		"900 × 4 KB, 100 × 1 MB":  append(sizesOf(900, 4*1024), sizesOf(100, 1<<20)...),
		"all under the minimum":   sizesOf(10, 4*1024),
		"all over the minimum":    sizesOf(10, 1<<20),
		"one exactly the minimum": {128 * 1024},
	}
	classes := []config.StorageClass{config.StorageClassStandardIA, config.StorageClassOneZoneIA,
		config.StorageClassGlacierIR, config.StorageClassIntelligentTiering}
	start := day(2027, 1, 1)
	for _, class := range classes {
		for name, sizes := range mixes {
			t.Run(string(class)+"/"+name, func(t *testing.T) {
				e := smallEntry(class, sizes, start)
				require.NoError(t, e.Validate())
				list, net := s3Month(e, sizes)
				assertAmount(t, list, net, e.monthly(e.PricedBytes(), e.Objects), "a month, as S3 bills each object")
				assertAmount(t, list, net, e.Cost(day(2027, 1, 1), day(2027, 2, 1)).Storage, "January")

				// Recorded without it, the minimum is the average's, which
				// errs low on a mix, and the fee is the most the bytes can
				// be monitored for, which errs high.
				e.Small = nil
				got := e.monthly(e.PricedBytes(), e.Objects)
				if class == config.StorageClassIntelligentTiering {
					assert.GreaterOrEqual(t, got.ListCost, list-1e-15, "the fee, sizes not known, errs high")
				} else {
					assert.LessOrEqual(t, got.ListCost, list+1e-15, "the minimum on the average errs low")
				}
			})
		}
	}
}

// TestAccrualEntry_PartOfItsObjectsErrsHigh: once part of an entry is
// deleted, which objects are left isn't known. What is left is billed at no
// less than S3 bills it, whichever objects they are, and so is an early
// deletion's charge for the part deleted.
func TestAccrualEntry_PartOfItsObjectsErrsHigh(t *testing.T) {
	small, large := sizesOf(900, 4*1024), sizesOf(100, 5<<20)
	sizes := append(append([]int64{}, small...), large...)
	start, gone := day(2027, 1, 1), day(2027, 1, 11)
	for _, class := range []config.StorageClass{config.StorageClassStandardIA, config.StorageClassIntelligentTiering} {
		for _, c := range []struct {
			name          string
			deleted, left []int64
		}{
			{"the large ones deleted", large, small},
			{"the small ones deleted", small, large},
		} {
			t.Run(string(class)+"/"+c.name, func(t *testing.T) {
				e := minEntry("part", "p", class, sumOf(sizes), int64(len(sizes)), start)
				s := pricingfallback.SmallObjectsOf(sizes...)
				e.Small = &s
				e.Closes = []AccrualClose{{ID: "part", At: gone, StoredBytes: sumOf(c.deleted), Objects: int64(len(c.deleted)),
					RemainingBytes: sumOf(c.left), RemainingObjects: int64(len(c.left)), Reason: CloseDelete}}
				require.NoError(t, e.Validate())
				list, net := s3Month(e, c.left)
				got := e.monthly(sumOf(c.left), int64(len(c.left)))
				assert.GreaterOrEqual(t, got.ListCost, list-1e-15, "what is left: at least as S3 bills it")
				assert.GreaterOrEqual(t, got.NetCost, net-1e-15, "what is left: net")
				assert.LessOrEqual(t, got.ListCost, s3Bound(e, c.left), "and no more than every object it could be")

				if class != config.StorageClassStandardIA {
					return
				}
				dl, _ := s3Month(e, c.deleted)
				charge := e.Cost(gone, gone.AddDate(0, 0, 1)).EarlyDeletion
				months := storageMonths(gone, start.AddDate(0, 0, e.MinDays))
				assert.GreaterOrEqual(t, charge.ListCost, dl*months-1e-15, "the early deletion of the part deleted")
			})
		}
	}
}

// s3Bound is the most a month of objects of sizes, part of e's, can bill:
// each of them, and as many of e's other small objects as could be among
// them, at the minimum.
func s3Bound(e AccrualEntry, sizes []int64) float64 {
	list, _ := s3Month(e, sizes)
	return list + float64(e.Small.Objects)*128*1024/(1<<30)*e.Rate.List + float64(len(sizes))/1000*e.Rate.MonitoringList
}

// TestAccrualEntry_ValidateRefusesSmallObjectsItCantHold: an entry's small
// objects are part of its own.
func TestAccrualEntry_ValidateRefusesSmallObjectsItCantHold(t *testing.T) {
	for name, s := range map[string]pricingfallback.SmallObjects{
		"more objects than its own": {Objects: 11, Bytes: 11},
		"more bytes than its own":   {Objects: 1, Bytes: 2 << 20},
		"none under 128 KB":         {Objects: 1, Bytes: 128 * 1024},
		"negative":                  {Objects: -1},
	} {
		t.Run(name, func(t *testing.T) {
			e := minEntry("bad", "p", config.StorageClassStandardIA, 1<<20, 10, day(2027, 1, 1))
			require.NoError(t, e.Validate())
			e.Small = &s
			assert.Error(t, e.Validate())
		})
	}
	e := minEntry("none", "p", config.StorageClassStandardIA, 1<<20, 0, day(2027, 1, 1))
	require.NoError(t, e.Validate())
	e.Small = &pricingfallback.SmallObjects{}
	assert.Error(t, e.Validate(), "an entry whose objects aren't known has no small objects to say")
}

// TestManager_RecordsAnUploadsSmallObjects: an upload recorded with its
// small objects (ClassUsage.Small) is priced per object, in its record's
// cost and in its accrual entry, which keeps them.
func TestManager_RecordsAnUploadsSmallObjects(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p", 100, 0, 0.8, 0.8))
	sizes := append(sizesOf(900, 4*1024), sizesOf(100, 5<<20)...)
	s := pricingfallback.SmallObjectsOf(sizes...)
	usage := []ClassUsage{{StorageClass: config.StorageClassStandardIA, SizeBytes: sumOf(sizes), Objects: int64(len(sizes)),
		Location: "s3://b/p", Small: &s}}
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "u", usage, "us-east-1", "u", "p", nil))

	again, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	l := again.AccrualLedger()
	require.Len(t, l.Entries, 1)
	e := l.Entries[0]
	require.NotNil(t, e.Small, "the entry keeps its small objects")
	assert.Equal(t, s, *e.Small)
	list, net := s3Month(e, sizes)
	assertAmount(t, list, net, e.monthly(e.PricedBytes(), e.Objects), "its month, per object")

	recs := again.GetReporter().SnapshotRecords()
	require.Len(t, recs, 1)
	want := list + float64(len(sizes))/1000*pricingfallback.PutRequestPrice(config.StorageClassStandardIA)
	assert.InDelta(t, want, recs[0].Amount().ListCost, 1e-12, "the record's month and its requests, per object")

	// Small objects the entry can't hold are dropped, with a warning, and it
	// is recorded on the average.
	isolateBudgetStore(t)
	m, err = NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	usage[0].Small = &pricingfallback.SmallObjects{Objects: 2000, Bytes: 1}
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "u", usage, "us-east-1", "u", "p", nil))
	require.Len(t, m.AccrualLedger().Entries, 1)
	assert.Nil(t, m.AccrualLedger().Entries[0].Small)
}

// TestProjectWindow_PricesANewUploadsSmallObjects: the gate prices an upload
// whose small objects it knows (NewUpload.Small) per object.
func TestProjectWindow_PricesANewUploadsSmallObjects(t *testing.T) {
	sizes := append(sizesOf(900, 4*1024), sizesOf(100, 5<<20)...)
	s := pricingfallback.SmallObjectsOf(sizes...)
	at := day(2027, 1, 1)
	jan := Window{Type: WindowMonthly, Start: at, End: day(2027, 2, 1)}
	u := NewUpload{Class: config.StorageClassStandardIA, Bytes: sumOf(sizes), Objects: int64(len(sizes)),
		Rate: tableRate(config.StorageClassStandardIA, 0.8), Small: &s}
	p, err := AccrualLedger{}.ProjectWindow(jan, "p", false, at, u)
	require.NoError(t, err)
	list, net := s3Month(smallEntry(config.StorageClassStandardIA, sizes, at), sizes)
	assertAmount(t, list, net, p.New, "January of the upload, per object")
}

// TestEstimateArchivalCost_BillsEachObjectWhenItKnowsThem: the estimate the
// gate checks and the record is priced from bills each object at the
// minimum when given its small objects, and charges INTELLIGENT_TIERING's
// fee, sizes not known, on as many objects as the bytes can hold, which
// errs high. On the average, 900 objects of 4 KB and 100 of 1 MB paid no
// fee, though 100 of them are monitored.
func TestEstimateArchivalCost_BillsEachObjectWhenItKnowsThem(t *testing.T) {
	pm := fallbackPricingManager(t)
	ctx := context.Background()
	sizes := append(sizesOf(900, 4*1024), sizesOf(100, 1<<20)...)
	s := pricingfallback.SmallObjectsOf(sizes...)
	gb := float64(sumOf(sizes)) / (1 << 30)
	fee := pricingfallback.IntelligentTieringMonitoringFee
	it, ia := config.StorageClassIntelligentTiering, config.StorageClassStandardIA

	est, err := pm.EstimateArchivalCost(ctx, gb, 1000, it, "us-east-1")
	require.NoError(t, err)
	assert.GreaterOrEqual(t, est.MonitoringCostListNet.ListCost, 100.0/1000*fee, "the fee, sizes not known, errs high")
	assert.InDelta(t, float64(pricingfallback.MonitoredAtMost(1000, sumOf(sizes)))/1000*fee, est.MonitoringCostListNet.ListCost, 1e-15)

	est, err = pm.estimateArchival(ctx, gb, 1000, &s, it, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 100.0/1000*fee, est.MonitoringCostListNet.ListCost, 1e-15, "the fee on the 100 objects of 128 KB or more")

	est, err = pm.estimateArchival(ctx, gb, 1000, &s, ia, "us-east-1")
	require.NoError(t, err)
	billed := float64(900*128*1024+100<<20) / (1 << 30)
	assert.InDelta(t, billed*pricingfallback.StoragePrice(ia), est.StorageCostListNet.ListCost, 1e-12, "each object at 128 KB or more")
}
