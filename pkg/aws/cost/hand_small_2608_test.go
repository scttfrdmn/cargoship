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

// #2608: a re-attribute's continuation stands for what is open of its entry
// from --at on, so it bills that as the entry would have: with the entry's
// small objects (Small, #2198) where all of it is open, and with small
// objects bounded from them (pricingfallback.SmallObjects.Part) where only
// part of it is. STANDARD_IA, ONEZONE_IA and GLACIER_IR then bill each
// object at no less than 128 KB, and INTELLIGENT_TIERING charges its fee on
// each object of 128 KB or more. A continuation without them was billed on
// its average object size, which billed a mix of sizes low in the first
// three, from the re-attribute on, and so was an early deletion charged to it.

// smallMix is the issue's mix: 10,000 objects of 1 KiB and 10 of 1 GiB.
func smallMix() (small, large []int64) {
	return sizesOf(10000, 1<<10), sizesOf(10, gib)
}

// smallHandClasses are the classes that bill an object by its size apart
// from its bytes: the three with a 128 KB minimum, and INTELLIGENT_TIERING.
var smallHandClasses = []config.StorageClass{config.StorageClassStandardIA, config.StorageClassOneZoneIA,
	config.StorageClassGlacierIR, config.StorageClassIntelligentTiering}

// smallHandEntry is "x", upload up-x's objects of sizes in class at
// testLocation, in project p, recorded at recordedAt with its small objects
// and its class's minimum.
func smallHandEntry(class config.StorageClass, sizes []int64) AccrualEntry {
	e := smallEntry(class, sizes, recordedAt)
	e.ID, e.UploadID, e.Location = "x", "up-x", testLocation
	return e
}

// smallHandTime is when the tests re-attribute: 10 days into the 30-day
// minimum of STANDARD_IA and ONEZONE_IA, and GLACIER_IR's of 90.
var smallHandTime = recordedAt.AddDate(0, 0, 10)

// reattributed is x re-attributed to project q at smallHandTime, in one
// save, and its continuation.
func reattributed(t *testing.T, x AccrualEntry) (AccrualLedger, AccrualEntry) {
	t.Helper()
	req := handReq(HandReattribute)
	req.Class, req.At = string(x.Class), smallHandTime
	out, rep, changed := planHandOf(t, req, handAll, x)
	require.True(t, changed)
	require.NoError(t, out.Validate())
	return out, entryByID(t, out, rep.ContinuationID)
}

// monthFrom is what e accrues in the 30 days from at.
func monthFrom(e AccrualEntry, at time.Time) pricelist.Amount {
	return e.Cost(at, at.AddDate(0, 0, 30)).Storage
}

// earlyDeletionAt is the early deletion e books when all of it is deleted
// at at.
func earlyDeletionAt(e AccrualEntry, at time.Time) pricelist.Amount {
	e.Closes = append(append([]AccrualClose(nil), e.Closes...), AccrualClose{ID: "gone", At: at, Whole: true, Reason: CloseDelete})
	return e.Cost(at, at.Add(time.Hour)).EarlyDeletion
}

// TestPlanHand_AContinuationKeepsItsEntrysSmallObjects: the continuation of
// a whole entry records the entry's small objects, so it bills a month, and
// an early deletion, as the entry would have, as S3 bills each object. The
// issue's STANDARD_IA entry billed $0.100095 a month net after it, against
// $0.112207 before. In the three classes with a 128 KB minimum the store is
// then format 2, as the entry's is.
func TestPlanHand_AContinuationKeepsItsEntrysSmallObjects(t *testing.T) {
	small, large := smallMix()
	sizes := append(append([]int64{}, small...), large...)
	for _, class := range smallHandClasses {
		t.Run(string(class), func(t *testing.T) {
			x := smallHandEntry(class, sizes)
			require.NoError(t, x.Validate())
			_, y := reattributed(t, x)

			require.NotNil(t, y.Small, "the continuation records the entry's small objects")
			assert.Equal(t, *x.Small, *y.Small)
			list, net := s3Month(x, sizes)
			assertAmount(t, list, net, y.monthly(y.PricedBytes(), y.Objects), "a month of it, as S3 bills each object")

			after := smallHandTime.AddDate(0, 0, 5)
			want := monthFrom(x, after)
			assertAmount(t, want.ListCost, want.NetCost, monthFrom(y, after), "a month after the re-attribute, as the entry would have booked it")
			if pricingfallback.MinBillableObjectBytes(class) == 0 {
				assert.Equal(t, 1, y.format(), "INTELLIGENT_TIERING's small objects are format 1, as the entry's are")
				return
			}
			early := earlyDeletionAt(x, after)
			require.Positive(t, early.ListCost)
			assertAmount(t, early.ListCost, early.NetCost, earlyDeletionAt(y, after), "an early deletion charged to it")
			assert.Equal(t, 2, x.format())
			assert.Equal(t, 2, y.format(), "the continuation's small objects are format 2, as the entry's are")
		})
	}
}

// TestPlanHand_AContinuationOfPartOfAnEntryBillsItNoLower: once part of the
// entry is deleted, which of its objects are left isn't known, and the
// entry bills what is left as if as many of its small objects as can be
// are among it in the three classes with a 128 KB minimum, and as many of
// its large ones as can be in INTELLIGENT_TIERING (SmallObjects.Bound). The
// continuation of what is left bills it the same from --at on, which is no
// lower than S3 bills it; and so does what it bills of any part of it
// deleted later, against what S3 bills that part.
func TestPlanHand_AContinuationOfPartOfAnEntryBillsItNoLower(t *testing.T) {
	small, large := smallMix()
	sizes := append(append([]int64{}, small...), large...)
	half := append(append([]int64{}, small[:5000]...), large[:5]...)
	for _, class := range smallHandClasses {
		for _, c := range []struct {
			name          string
			deleted, left []int64
			raw           bool
		}{
			{"the large ones deleted", large, small, false},
			{"the small ones deleted", small, large, false},
			{"half of each deleted", half, half, false},
			{"half of each deleted, in raw bytes", half, half, true},
		} {
			t.Run(string(class)+"/"+c.name, func(t *testing.T) {
				x := smallHandEntry(class, sizes)
				x.Closes = []AccrualClose{{ID: "part", At: smallHandTime.Add(-24 * time.Hour), StoredBytes: sumOf(c.deleted), Objects: int64(len(c.deleted)),
					RemainingBytes: sumOf(c.left), RemainingObjects: int64(len(c.left)), Raw: c.raw, Reason: CloseDelete}}
				require.NoError(t, x.Validate())
				bytes, objects, open := x.openSize()
				require.True(t, open)
				require.Equal(t, sumOf(c.left), bytes)
				require.Equal(t, int64(len(c.left)), objects)
				_, y := reattributed(t, x)
				require.NoError(t, y.Validate())

				after := smallHandTime.AddDate(0, 0, 5)
				want := monthFrom(x, after)
				got := monthFrom(y, after)
				assertAmount(t, want.ListCost, want.NetCost, got, "a month after the re-attribute, as the entry would have booked it")
				list, net := s3Month(x, c.left)
				month := y.monthly(y.PricedBytes(), y.Objects)
				assert.GreaterOrEqual(t, month.ListCost, list-1e-15, "a month of it: no lower than S3 bills what is left")
				assert.GreaterOrEqual(t, month.NetCost, net-1e-15, "net")
				if pricingfallback.MinBillableObjectBytes(class) != 0 {
					early := earlyDeletionAt(x, after)
					assertAmount(t, early.ListCost, early.NetCost, earlyDeletionAt(y, after), "an early deletion charged to it")
				}

				// Part of what is left deleted later: what the continuation
				// bills of each part is no lower than S3 bills it.
				first, second := c.left[:len(c.left)/2], c.left[len(c.left)/2:]
				for _, p := range [][2][]int64{{first, second}, {second, first}} {
					gone, rest := p[0], p[1]
					restList, _ := s3Month(x, rest)
					got := y.monthly(sumOf(rest), int64(len(rest)))
					assert.GreaterOrEqual(t, got.ListCost, restList-1e-15, "what is left of it after a later deletion")
					if pricingfallback.MinBillableObjectBytes(class) != 0 {
						goneList, _ := s3Month(x, gone)
						got := y.monthly(sumOf(gone), int64(len(gone)))
						assert.GreaterOrEqual(t, got.ListCost, goneList-1e-15, "what a later deletion takes of it, for its early deletion")
					}
				}
			})
		}
	}
}

// TestPlanRebalance_ANewCohortBillsEachChunk: a balance's new chunks, given
// with their small objects (AccrualRebalance.Small), open an entry that
// records them, so it bills each chunk as S3 does, its early deletion too.
// A balance's last chunk is often small: one of 64 MiB and one of 10 KiB in
// STANDARD_IA, billed on their average size, left 118 KiB of the second's
// minimum out. Small objects the chunks can't hold refuse the record.
func TestPlanRebalance_ANewCohortBillsEachChunk(t *testing.T) {
	primary, w := primaryOf()
	at := recordedAt.AddDate(0, 0, 10)
	sizes := []int64{64 << 20, 10 << 10}
	r, _ := rebalanceOf(t, w, balanceRun{at: at, from: 500, sizes: sizes})
	s := pricingfallback.SmallObjectsOf(sizes...)
	r.Small = &s
	l, rep := rebalance(t, AccrualLedger{Entries: []AccrualEntry{primary}}, r, at)
	require.NotNil(t, rep.Opened)
	e := cohortOfRange(t, l, ChunkRange{From: 500, To: 501})
	require.NotNil(t, e.Small, "the entry records the new chunks' small objects")
	assert.Equal(t, s, *e.Small)
	list, net := s3Month(e, sizes)
	assertAmount(t, list, net, e.monthly(e.PricedBytes(), e.Objects), "a month of the new chunks, as S3 bills each")
	assert.Equal(t, 2, e.format())

	bad := r
	bad.Small = &pricingfallback.SmallObjects{Objects: 3, Bytes: 1}
	_, _, err := planRebalance(AccrualLedger{Entries: []AccrualEntry{primary}}, bad, at, func(*AccrualEntry) {})
	assert.ErrorContains(t, err, "its new chunks' small objects")
}
