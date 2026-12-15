package cost

import (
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
