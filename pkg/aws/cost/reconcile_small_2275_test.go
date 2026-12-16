package cost

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// mixedListed is an upload's data of 40 objects of 4 KB and 4 of 1 MiB in
// STANDARD_IA as a listing counts it, Data and Small, stored an hour after
// the tests' entries were recorded.
func mixedListed() (ListedUpload, pricingfallback.SmallObjects) {
	var s ListedSmall
	for range 40 {
		s.Add(4 << 10)
	}
	for range 4 {
		s.Add(1 << 20)
	}
	u := storedUpload(dataIn("STANDARD_IA", s.Bytes, s.Objects))
	u.Small = map[string]ListedSmall{"STANDARD_IA": s}
	return u, s.Small
}

// TestPlanReconcile_OpensAClassWholeWithItsListedSmallObjects pins #2275: an
// entry reconcile opens of a class's whole data, as listed, takes the small
// objects the listing counted there (ListedUpload.Small), and is billed per
// object, as S3 bills it. One whose listing didn't count them, or counted
// other data than the entry's, is billed on the average, as before.
func TestPlanReconcile_OpensAClassWholeWithItsListedSmallObjects(t *testing.T) {
	u, small := mixedListed()
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true,
		Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-s": u})}})
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
	require.Len(t, out.Entries, 1)
	if assert.NotNil(t, out.Entries[0].Small) {
		assert.Equal(t, small, *out.Entries[0].Small)
	}

	for name, s := range map[string]map[string]ListedSmall{
		"none counted":      nil,
		"other data's":      {"STANDARD_IA": {Objects: 43, Bytes: u.Small["STANDARD_IA"].Bytes, Small: small}},
		"another class's":   {"GLACIER_IR": u.Small["STANDARD_IA"]},
		"one that can't be": {"STANDARD_IA": {Objects: 44, Bytes: u.Small["STANDARD_IA"].Bytes, Small: pricingfallback.SmallObjects{Objects: 45}}},
	} {
		t.Run(name, func(t *testing.T) {
			v := u
			v.Small = s
			out, _ := planOf(t, ReconcileRequest{Project: "p", Adopt: true,
				Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-s": v})}})
			require.Len(t, out.Entries, 1)
			assert.Nil(t, out.Entries[0].Small, "billed on the average")
		})
	}
}

// TestListedSmall_OnlyAClassWhole pins #2275's binding: an entry reconcile
// opens of part of a class's data, a balance's cohort (chunks) or what is
// left of the class once the cohorts are taken out (splitListed), takes no
// small objects, as the listing doesn't count them apart.
func TestListedSmall_OnlyAClassWhole(t *testing.T) {
	u, small := mixedListed()
	p := &reconcilePlan{req: ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-s": u})}},
		byKey: map[string]int{testLocation: 0}}
	whole := u.Data["STANDARD_IA"]
	if got := p.listedSmall(testLocation, "up-s", "STANDARD_IA", whole, nil); assert.NotNil(t, got) {
		assert.Equal(t, small, *got)
	}
	part := whole
	part.Objects, part.Bytes = part.Objects-1, part.Bytes-(1<<20)
	for name, got := range map[string]*pricingfallback.SmallObjects{
		"a cohort's chunks":        p.listedSmall(testLocation, "up-s", "STANDARD_IA", whole, &ChunkRange{From: 1, To: 2}),
		"the rest of the class":    p.listedSmall(testLocation, "up-s", "STANDARD_IA", part, nil),
		"another upload's":         p.listedSmall(testLocation, "up-t", "STANDARD_IA", whole, nil),
		"a location not listed":    p.listedSmall("s3://b/q", "up-s", "STANDARD_IA", whole, nil),
		"a class it holds none in": p.listedSmall(testLocation, "up-s", "GLACIER_IR", whole, nil),
	} {
		assert.Nil(t, got, name)
	}
}

// TestPlanReconcile_AResizeKeepsTheListedSmallObjectsAndThePast pins that a
// later correction of an entry opened with its listed small objects
// (resize) re-prices none of its past: what it booked before the snapshot
// stays, and what is left after is bounded (SmallObjects.Bound), erring
// high, never below the average's figure.
func TestPlanReconcile_AResizeKeepsTheListedSmallObjectsAndThePast(t *testing.T) {
	u, small := mixedListed()
	out, _ := planOf(t, ReconcileRequest{Project: "p", Adopt: true,
		Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-s": u})}})
	require.Len(t, out.Entries, 1)
	opened := out.Entries[0]
	require.NotNil(t, opened.Small)
	later := reconcileAt.AddDate(0, 2, 0)
	before := opened.Cost(opened.Start, later)

	// Half of the small objects deleted since.
	v := u
	left := u.Small["STANDARD_IA"]
	left.Objects, left.Bytes = left.Objects-20, left.Bytes-20*(4<<10)
	v.Data = dataIn("STANDARD_IA", left.Bytes, left.Objects)
	v.Small = map[string]ListedSmall{"STANDARD_IA": left}
	out2, rep, err := planReconcile(out, ReconcileRequest{Project: "p", At: later,
		Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-s": v})}}, testOpen, nil)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileResized}, codesOf(rep))
	resized := entryByID(t, out2, opened.ID)
	require.NotNil(t, resized.Small, "it keeps its small objects")
	assert.Equal(t, small, *resized.Small)
	assert.Equal(t, before.Storage, resized.Cost(resized.Start, later).Storage, "its past isn't re-priced")

	// After the snapshot, what is left is billed no lower than on its
	// average, and no lower than S3 bills it.
	month := later.AddDate(0, 1, 0)
	from := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC)
	got := resized.Cost(from, from.AddDate(0, 1, 0)).Storage
	averaged := resized
	averaged.Small = nil
	assert.GreaterOrEqual(t, got.ListCost, averaged.Cost(from, from.AddDate(0, 1, 0)).Storage.ListCost)
	exact := float64(20*pricingfallback.SmallObjectBytes+4<<20) / (1 << 30) * resized.Rate.List
	assert.GreaterOrEqual(t, got.ListCost, exact-1e-12)
	assert.Equal(t, config.StorageClassStandardIA, resized.Class)
}

// listedOf is an upload's data in class as a listing counts it, Data and
// Small: small objects of smallSize and large ones of largeSize.
func listedOf(class string, small, smallSize, large, largeSize int64) ListedUpload {
	var s ListedSmall
	for range small {
		s.Add(smallSize)
	}
	for range large {
		s.Add(largeSize)
	}
	u := storedUpload(dataIn(class, s.Bytes, s.Objects))
	u.Small = map[string]ListedSmall{class: s}
	return u
}

// monitoredIn is how many objects a calendar month of en, the one starting
// at from, charges INTELLIGENT_TIERING's monitoring fee on: its storage less
// what its bytes cost, in thousands of the fee.
func monitoredIn(t *testing.T, en AccrualEntry, from time.Time, objects, bytes int64) float64 {
	t.Helper()
	r := en.rateAt(from)
	require.Positive(t, r.MonitoringList, "INTELLIGENT_TIERING's fee is priced")
	billed, _ := pricingfallback.BilledObjects(en.Class, objects, bytes, nil, objects, bytes)
	got := en.Cost(from, from.AddDate(0, 1, 0)).Storage.ListCost
	return (got - billed.ClassGB*r.List) / r.MonitoringList * 1000
}

// TestPlanReconcile_ChargesTheMonitoringFeeHighAfterAPartialClose pins #2275
// for INTELLIGENT_TIERING. An entry reconcile opens of a class's whole data
// with its listed small objects charges the monitoring fee on exactly the
// objects of 128 KB or more, 10 of 990 of 4 KiB and 10 of 1 MiB, where on
// the average it was charged on as many as the bytes can hold, 110, which
// errs high. A later correction lists what is there then, which need not be
// part of what the entry recorded: the 990 merged into 4 of about 1 MiB,
// 14 large objects. SmallObjects.Bound, which takes what is left for part
// of the set, charged 10 of them, low. A correction's remainder is charged
// on as many as the bytes can hold again (#2275 review).
//
// #2428 review, round 2: so is a deletion's. What it leaves is a listing
// after it of every data object under the upload's root, which can hold
// objects the set didn't: 4 of 200,000 B beside the 10 of 1 MiB, copies a
// direct upload before v0.44.0 left, say, were charged as 10 where S3
// charges 14. What a close in raw bytes leaves is part of what was open,
// and is charged as that was.
func TestPlanReconcile_ChargesTheMonitoringFeeHighAfterAPartialClose(t *testing.T) {
	const it = "INTELLIGENT_TIERING"
	u := listedOf(it, 990, 4<<10, 10, 1<<20)
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true,
		Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-s": u})}})
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
	require.Len(t, out.Entries, 1)
	opened := out.Entries[0]
	require.Equal(t, config.StorageClassIntelligentTiering, opened.Class)
	require.NotNil(t, opened.Small)
	m := u.Data[it]
	first := time.Date(reconcileAt.Year(), reconcileAt.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	assert.InDelta(t, 10, monitoredIn(t, opened, first, m.Objects, m.Bytes), 1e-6, "the fee on exactly the large objects")
	averaged := opened
	averaged.Small = nil
	assert.InDelta(t, float64(pricingfallback.MonitoredAtMost(m.Objects, m.Bytes)),
		monitoredIn(t, averaged, first, m.Objects, m.Bytes), 1e-6, "on the average, as many as the bytes can hold")
	require.Equal(t, int64(110), pricingfallback.MonitoredAtMost(m.Objects, m.Bytes))
	// monthAfter is the first of the month after at's.
	monthAfter := func(at time.Time) time.Time {
		return time.Date(at.Year(), at.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	}

	later := reconcileAt.AddDate(0, 2, 0)
	v := storedUpload(dataIn(it, m.Bytes, 14))
	var merged ListedSmall
	for range 14 {
		merged.Add(m.Bytes / 14)
	}
	merged.Bytes = m.Bytes
	v.Small = map[string]ListedSmall{it: merged}
	out2, rep, err := planReconcile(out, ReconcileRequest{Project: "p", At: later,
		Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-s": v})}}, testOpen, nil)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileResized}, codesOf(rep))
	resized := entryByID(t, out2, opened.ID)

	t.Run("a correction", func(t *testing.T) {
		assert.InDelta(t, 14, monitoredIn(t, resized, monthAfter(later), 14, m.Bytes), 1e-6,
			"each of the 14 large objects a correction found, not 10")
	})
	t.Run("a deletion", func(t *testing.T) {
		deleted := opened
		deleted.Closes = []AccrualClose{{ID: "d1", At: reconcileAt.AddDate(0, 0, 1), Reason: CloseDelete,
			StoredBytes: 5 * 4 << 10, Objects: 5, RemainingBytes: m.Bytes - 5*4<<10, RemainingObjects: m.Objects - 5}}
		left := m.Bytes - 5*4<<10
		require.Equal(t, int64(110), pricingfallback.MonitoredAtMost(m.Objects-5, left))
		assert.InDelta(t, 110, monitoredIn(t, deleted, monthAfter(reconcileAt.AddDate(0, 0, 1)), m.Objects-5, left), 1e-6,
			"what a deletion's listing found left need not be part of the set: as many as the bytes can hold")
	})
	t.Run("a deletion that leaves objects the set didn't hold", func(t *testing.T) {
		at := reconcileAt.AddDate(0, 0, 1)
		left := int64(10<<20 + 4*200_000)
		out3, rep, err := planDeletion(out, AccrualDeletion{UploadID: opened.UploadID, Location: testLocation, Reason: CloseDelete,
			Classes: map[string]DeletedClass{it: {DeletedBytes: 990 * 4 << 10, DeletedObjects: 990, RemainingBytes: left,
				RemainingObjects: 14}}}, at)
		require.NoError(t, err)
		require.Len(t, rep.Closed, 1)
		deleted := entryByID(t, out3, opened.ID)
		require.Len(t, deleted.Closes, 1)
		require.False(t, deleted.Closes[0].Whole)
		assert.InDelta(t, 14, monitoredIn(t, deleted, monthAfter(at), 14, left), 1e-6,
			"S3 charges the fee on each of the 14 objects of 128 KB or more the deletion left, not 10")
	})
	t.Run("a correction, then a close in raw bytes", func(t *testing.T) {
		// The raw close leaves 13 of the 14 the correction listed, which
		// are as much a listing's as they were.
		at := later.AddDate(0, 0, 1)
		closed := resized
		closed.Closes = append(slices.Clone(resized.Closes), AccrualClose{ID: "w1", At: at, Reason: CloseDelete, Raw: true,
			StoredBytes: m.Bytes / 14, Objects: 1, RemainingBytes: m.Bytes - m.Bytes/14, RemainingObjects: 13})
		left := m.Bytes - m.Bytes/14
		assert.InDelta(t, 13, monitoredIn(t, closed, monthAfter(at), 13, left), 1e-6,
			"each of the 13 large objects left of what the correction found")
	})
}
