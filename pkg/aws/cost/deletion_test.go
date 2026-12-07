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

// deletionAt is the tests' deletion: 10 days after the entries were
// recorded, within every class's minimum storage duration.
var deletionAt = recordedAt.AddDate(0, 0, 10)

// wholeDeletion is a delete of every object of upload under testLocation.
func wholeDeletion(upload string) AccrualDeletion {
	return AccrualDeletion{UploadID: upload, Location: testLocation, Reason: CloseDelete, By: "host-1", Whole: true}
}

// partialDeletion is a deletion of upload under testLocation, by reason, of
// what classes gives.
func partialDeletion(upload string, reason CloseReason, classes map[string]DeletedClass) AccrualDeletion {
	return AccrualDeletion{UploadID: upload, Location: testLocation, Reason: reason, Classes: classes}
}

// deletionOf plans d at at against entries.
func deletionOf(t *testing.T, d AccrualDeletion, at time.Time, entries ...AccrualEntry) (AccrualLedger, DeletionReport) {
	t.Helper()
	out, rep, err := planDeletion(AccrualLedger{Entries: entries}, d, at)
	require.NoError(t, err)
	return out, rep
}

// closedCodes is the codes of rep's closes, in order.
func closedCodes(rep DeletionReport) []DeletionCode {
	var out []DeletionCode
	for _, c := range rep.Closed {
		out = append(out, c.Code)
	}
	return out
}

// leftCodes is the codes of rep's skips, in order.
func leftCodes(rep DeletionReport) []DeletionCode {
	var out []DeletionCode
	for _, s := range rep.Skipped {
		out = append(out, s.Code)
	}
	return out
}

// isOpen reports whether entry id is open in l.
func isOpen(t *testing.T, l AccrualLedger, id string) bool {
	t.Helper()
	e := entryByID(t, l, id)
	_, closed := e.ClosedAt()
	return !closed
}

// TestPlanDeletion_EachClassMinimum: a delete within a class's minimum
// storage duration books the rest of it at the entry's rates, which the
// entry's cost holds at the deletion; a class with none books nothing
// (#1473).
func TestPlanDeletion_EachClassMinimum(t *testing.T) {
	for _, tc := range []struct {
		class config.StorageClass
		days  int
	}{
		{config.StorageClassStandard, 0},
		{config.StorageClassIntelligentTiering, 0},
		{config.StorageClassStandardIA, 30},
		{config.StorageClassOneZoneIA, 30},
		{config.StorageClassGlacierIR, 90},
		{config.StorageClassGlacier, 90},
		{config.StorageClassDeepArchive, 180},
	} {
		t.Run(string(tc.class), func(t *testing.T) {
			require.Equal(t, tc.days, pricingfallback.MinStorageDays(tc.class), "the class's minimum, as #1473 gives it")
			e := locatedEntry("a", "p", tc.class, 10*gib, 10*gib, 10)
			out, rep := deletionOf(t, wholeDeletion(e.UploadID), deletionAt, e)
			require.Equal(t, []DeletionCode{DeletionClosed}, closedCodes(rep))
			c := rep.Closed[0]
			assert.Equal(t, 10*gib, c.DeletedBytes)
			assert.Equal(t, int64(10), c.DeletedObjects)

			want := pricelist.Amount{}
			if tc.days > 0 {
				want = e.monthly(10*gib, 10).Times(storageMonths(deletionAt, recordedAt.AddDate(0, 0, tc.days)))
				require.Positive(t, want.NetCost)
			}
			assertAmount(t, want.ListCost, want.NetCost, c.EarlyDeletion, "the rest of the minimum, at the entry's rates")
			got := entryByID(t, out, e.ID)
			assertAmount(t, want.ListCost, want.NetCost, got.Cost(deletionAt, deletionAt.Add(time.Second)).EarlyDeletion, "booked at the deletion")
			end, closed := got.ClosedAt()
			require.True(t, closed)
			assert.Equal(t, deletionAt, end)
			assert.Equal(t, []AccrualClose{{ID: c.CloseID, At: deletionAt, Whole: true, Reason: CloseDelete, By: "host-1"}}, got.Closes)
		})
	}
}

// TestPlanDeletion_AfterTheMinimum: a delete once a class's minimum has run,
// or on the day it ends, books no early deletion.
func TestPlanDeletion_AfterTheMinimum(t *testing.T) {
	for _, class := range []config.StorageClass{
		config.StorageClassStandardIA, config.StorageClassOneZoneIA, config.StorageClassGlacierIR,
		config.StorageClassGlacier, config.StorageClassDeepArchive,
	} {
		end := recordedAt.AddDate(0, 0, pricingfallback.MinStorageDays(class))
		for _, at := range []time.Time{end, end.AddDate(0, 0, 1)} {
			e := locatedEntry("a", "p", class, 10*gib, 10*gib, 10)
			out, rep := deletionOf(t, wholeDeletion(e.UploadID), at, e)
			require.Equal(t, []DeletionCode{DeletionClosed}, closedCodes(rep), "%s at %s", class, at)
			assert.Zero(t, rep.Closed[0].EarlyDeletion, "%s at %s", class, at)
			got := entryByID(t, out, e.ID)
			assert.Zero(t, got.Cost(recordedAt, at.AddDate(1, 0, 0)).EarlyDeletion, "%s at %s", class, at)
		}
	}
}

// TestPlanDeletion_PartialPrune: a prune closes what it deleted of its
// class, which books the rest of the minimum on that part only, and the
// entry accrues on what is left; a later prune of the rest closes it.
func TestPlanDeletion_PartialPrune(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	out, rep := deletionOf(t, partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"GLACIER_IR": {DeletedBytes: 4 * gib, DeletedObjects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6},
	}), deletionAt, e)
	require.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(rep))
	c := rep.Closed[0]
	assert.Equal(t, [4]int64{4 * gib, 4, 6 * gib, 6}, [4]int64{c.DeletedBytes, c.DeletedObjects, c.RemainingBytes, c.RemainingObjects})
	want := e.monthly(4*gib, 4).Times(storageMonths(deletionAt, recordedAt.AddDate(0, 0, 90)))
	assertAmount(t, want.ListCost, want.NetCost, c.EarlyDeletion, "the pruned part's rest of the minimum")
	pruned := entryByID(t, out, e.ID)
	bytes, objects, open := pruned.openSize()
	require.True(t, open)
	assert.Equal(t, [2]int64{6 * gib, 6}, [2]int64{bytes, objects}, "accrues on what is left")
	require.Len(t, pruned.Closes, 1)
	assert.Equal(t, AccrualClose{ID: c.CloseID, At: deletionAt, StoredBytes: 4 * gib, Objects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6, Reason: ClosePrune}, pruned.Closes[0])

	later := deletionAt.AddDate(0, 0, 5)
	out, rep, err := planDeletion(out, partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"glacier-ir": {DeletedBytes: 6 * gib, DeletedObjects: 6},
	}), later)
	require.NoError(t, err)
	require.Equal(t, []DeletionCode{DeletionClosed}, closedCodes(rep), "nothing left in the class: closed whole")
	want = e.monthly(6*gib, 6).Times(storageMonths(later, recordedAt.AddDate(0, 0, 90)))
	assertAmount(t, want.ListCost, want.NetCost, rep.Closed[0].EarlyDeletion, "the rest's rest of the minimum")
	assert.False(t, isOpen(t, out, e.ID))
}

// TestPlanDeletion_FailedPartWay: a delete S3 refused some objects of
// closes only what it confirmed deleted. The entry stays open on the objects
// left, and a class it deleted nothing in isn't touched (#1473: a delete
// that fails part-way must not close data still stored).
func TestPlanDeletion_FailedPartWay(t *testing.T) {
	ia := locatedEntry("ia", "p", config.StorageClassStandardIA, 3*gib, 3*gib, 3)
	glacier := locatedEntry("gl", "p", config.StorageClassGlacier, gib, gib, 1)
	glacier.UploadID = ia.UploadID
	out, rep := deletionOf(t, partialDeletion(ia.UploadID, CloseDelete, map[string]DeletedClass{
		"STANDARD_IA": {DeletedBytes: 2 * gib, DeletedObjects: 2, RemainingBytes: gib, RemainingObjects: 1},
	}), deletionAt, ia, glacier)
	require.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(rep))
	assert.Equal(t, ia.ID, rep.Closed[0].EntryID)
	left := entryByID(t, out, ia.ID)
	bytes, objects, open := left.openSize()
	require.True(t, open, "the object S3 didn't delete is still stored")
	assert.Equal(t, [2]int64{gib, 1}, [2]int64{bytes, objects})
	assert.Empty(t, entryByID(t, out, glacier.ID).Closes, "nothing of its class was deleted")
	assert.Empty(t, rep.Skipped)
	assert.Empty(t, rep.Untracked)
}

// TestPlanDeletion_TellsEntriesApart: a deletion closes the upload's open
// entries by its upload ID, and only those it can tell apart.
func TestPlanDeletion_TellsEntriesApart(t *testing.T) {
	located := func(id string, class config.StorageClass, loc string) AccrualEntry {
		e := locatedEntry(id, "p", class, gib, gib, 1)
		e.UploadID, e.Location = "up-1", loc
		return e
	}
	for _, tc := range []struct {
		name    string
		entries []AccrualEntry
		d       AccrualDeletion
		closed  []string // entry ids
		left    []DeletionCode
	}{
		{name: "its location", entries: []AccrualEntry{located("a", config.StorageClassStandard, testLocation)},
			d: wholeDeletion("up-1"), closed: []string{"a"}},
		{name: "its location spelled another way", entries: []AccrualEntry{located("a", config.StorageClassStandard, "s3://b//p/")},
			d: wholeDeletion("up-1"), closed: []string{"a"}},
		{name: "a deletion's location spelled another way", entries: []AccrualEntry{located("a", config.StorageClassStandard, testLocation)},
			d: AccrualDeletion{UploadID: "up-1", Location: "s3://b/p/", Reason: CloseScuttle, Whole: true}, closed: []string{"a"}},
		{name: "no location: matched by upload ID", entries: []AccrualEntry{located("a", config.StorageClassStandard, "")},
			d: wholeDeletion("up-1"), closed: []string{"a"}},
		{name: "another location: another copy", entries: []AccrualEntry{located("a", config.StorageClassStandard, "s3://b/other")},
			d: wholeDeletion("up-1"), left: []DeletionCode{DeletionElsewhere}},
		{name: "another bucket", entries: []AccrualEntry{located("a", config.StorageClassStandard, "s3://c/p")},
			d: wholeDeletion("up-1"), left: []DeletionCode{DeletionElsewhere}},
		{name: "a location that isn't one", entries: []AccrualEntry{located("a", config.StorageClassStandard, "b/p")},
			d: wholeDeletion("up-1"), left: []DeletionCode{DeletionBadLocation}},
		// S3 confirmed nothing of the upload is left there, so a whole
		// deletion closes every entry there, whichever is whose (#1913 review,
		// I-2); a partial one can't tell which holds what it deleted.
		{name: "two in one class", entries: []AccrualEntry{
			located("a", config.StorageClassStandard, testLocation), located("b", config.StorageClassStandard, ""),
			located("c", config.StorageClassGlacier, testLocation),
		}, d: wholeDeletion("up-1"), closed: []string{"a", "c", "b"}},
		{name: "two in one class, a partial deletion", entries: []AccrualEntry{
			located("a", config.StorageClassStandard, testLocation), located("b", config.StorageClassStandard, ""),
			located("c", config.StorageClassGlacier, testLocation),
		}, d: partialDeletion("up-1", ClosePrune, map[string]DeletedClass{
			"STANDARD": {DeletedBytes: gib / 2, DeletedObjects: 1, RemainingBytes: gib / 2, RemainingObjects: 1},
			"GLACIER":  {DeletedBytes: gib / 2, DeletedObjects: 1, RemainingBytes: gib / 2, RemainingObjects: 1},
		}), closed: []string{"c"}, left: []DeletionCode{DeletionAmbiguous, DeletionAmbiguous}},
		{name: "two in one class, one elsewhere", entries: []AccrualEntry{
			located("a", config.StorageClassStandard, testLocation), located("b", config.StorageClassStandard, "s3://b/other"),
		}, d: wholeDeletion("up-1"), closed: []string{"a"}, left: []DeletionCode{DeletionElsewhere}},
		{name: "no location, and a copy elsewhere", entries: []AccrualEntry{
			located("a", config.StorageClassStandard, ""), located("b", config.StorageClassGlacier, "s3://b/other"),
		}, d: wholeDeletion("up-1"), left: []DeletionCode{DeletionElsewhere, DeletionAmbiguous}},
		{name: "two projects", entries: func() []AccrualEntry {
			a, b := located("a", config.StorageClassStandard, testLocation), located("b", config.StorageClassGlacier, testLocation)
			b.Project = "q"
			return []AccrualEntry{a, b}
		}(), d: wholeDeletion("up-1"), closed: []string{"a", "b"}},
		{name: "two projects, a partial deletion", entries: func() []AccrualEntry {
			a, b := located("a", config.StorageClassStandard, testLocation), located("b", config.StorageClassGlacier, testLocation)
			b.Project = "q"
			return []AccrualEntry{a, b}
		}(), d: partialDeletion("up-1", ClosePrune, map[string]DeletedClass{
			"STANDARD": {DeletedBytes: gib / 2, DeletedObjects: 1, RemainingBytes: gib / 2, RemainingObjects: 1},
		}), left: []DeletionCode{DeletionMixedProjects, DeletionMixedProjects}},
		{name: "another upload", entries: []AccrualEntry{located("a", config.StorageClassStandard, testLocation)},
			d: wholeDeletion("up-2")},
		{name: "already closed", entries: func() []AccrualEntry {
			a := located("a", config.StorageClassStandard, testLocation)
			a.Closes = []AccrualClose{{ID: "x", At: deletionAt.Add(-time.Hour), Whole: true, Reason: CloseDelete}}
			return []AccrualEntry{a}
		}(), d: wholeDeletion("up-1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, rep := deletionOf(t, tc.d, deletionAt, tc.entries...)
			var closed []string
			for _, c := range rep.Closed {
				closed = append(closed, c.EntryID)
			}
			assert.Equal(t, tc.closed, closed)
			assert.Equal(t, tc.left, leftCodes(rep))
			for _, e := range tc.entries {
				before := len(e.Closes)
				after := len(entryByID(t, out, e.ID).Closes)
				if assert.Contains(t, []int{before, before + 1}, after) && after > before {
					assert.Contains(t, tc.closed, e.ID, "only what it reports is closed")
				}
			}
			for _, s := range rep.Skipped {
				assert.True(t, isOpen(t, out, s.EntryID), "what it leaves is open")
			}
		})
	}
}

// TestPlanDeletion_AfterAReconcile: a prune whose result a reconcile listed
// isn't closed again, whenever it is dated: what is open of the entry is
// already what the prune left, since the reconcile's correction closed it.
// Closed twice, 4 GiB of GLACIER_IR would book its early deletion for 6.4
// GiB (#1892 and #1913 reviews). A later prune of more closes what is open
// beyond what it left.
func TestPlanDeletion_AfterAReconcile(t *testing.T) {
	prune := partialDeletion("up-a", ClosePrune, map[string]DeletedClass{
		"GLACIER_IR": {DeletedBytes: 4 * gib, DeletedObjects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6},
	})
	corrected := func(at time.Time) AccrualEntry {
		e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
		e.Closes = []AccrualClose{{ID: "rec", At: at, StoredBytes: 4 * gib, Objects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6, Reason: CloseReconcile}}
		return e
	}
	minEnd := recordedAt.AddDate(0, 0, 90)

	for name, reconciledAt := range map[string]time.Time{"after": deletionAt.Add(time.Hour), "at": deletionAt} {
		t.Run("a reconcile "+name+" the deletion", func(t *testing.T) {
			e := corrected(reconciledAt)
			out, rep := deletionOf(t, prune, deletionAt, e)
			assert.Empty(t, rep.Closed)
			assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(rep))
			got := entryByID(t, out, e.ID)
			bytes, objects, open := got.openSize()
			require.True(t, open)
			assert.Equal(t, [2]int64{6 * gib, 6}, [2]int64{bytes, objects}, "what S3 stores")
			want := e.monthly(4*gib, 4).Times(storageMonths(reconciledAt, minEnd))
			assertAmount(t, want.ListCost, want.NetCost, got.earlyDeletionBooked(), "the 4 GiB's rest of the minimum, once")
		})
	}

	t.Run("a later prune of more", func(t *testing.T) {
		e := corrected(deletionAt.Add(-time.Hour))
		out, rep := deletionOf(t, partialDeletion("up-a", ClosePrune, map[string]DeletedClass{
			"GLACIER_IR": {DeletedBytes: 2 * gib, DeletedObjects: 2, RemainingBytes: 4 * gib, RemainingObjects: 4},
		}), deletionAt, e)
		assert.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(rep))
		got := entryByID(t, out, e.ID)
		bytes, objects, _ := got.openSize()
		assert.Equal(t, [2]int64{4 * gib, 4}, [2]int64{bytes, objects})
	})

	t.Run("an entry a reconcile opened after the deletion", func(t *testing.T) {
		e := locatedEntry("a", "p", config.StorageClassGlacierIR, 0, 6*gib, 6)
		e.Origin, e.Start, e.AccrueFrom = AccrualReconciled, deletionAt.Add(time.Hour), deletionAt.Add(time.Hour)
		_, rep := deletionOf(t, prune, deletionAt, e)
		assert.Empty(t, rep.Closed)
		assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(rep))
	})
}

// TestPlanDeletion_UntrackedClass: a class a deletion deleted data in that
// no open entry of the upload is in is reported, and closes nothing.
func TestPlanDeletion_UntrackedClass(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	_, rep := deletionOf(t, partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"GLACIER": {DeletedBytes: gib, DeletedObjects: 1, RemainingBytes: gib, RemainingObjects: 1},
	}), deletionAt, e)
	assert.Empty(t, rep.Closed)
	assert.Equal(t, []string{"GLACIER"}, rep.Untracked)
}

// TestPlanDeletion_IsTheSameOnAReplan: a plan of one deletion at one time
// writes the same close ids each time, and a plan on its own result
// closes nothing more.
func TestPlanDeletion_IsTheSameOnAReplan(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	d := wholeDeletion(e.UploadID)
	out, first := deletionOf(t, d, deletionAt, e)
	_, again := deletionOf(t, d, deletionAt, e)
	assert.Equal(t, first, again)
	_, rep, err := planDeletion(out, d, deletionAt)
	require.NoError(t, err)
	assert.Empty(t, rep.Closed)
	assert.Empty(t, rep.Skipped)

	// A partial deletion planned again on its own result finds what is open
	// already what it left, and closes nothing more (#1913 review, N1).
	e = locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	d = partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"GLACIER_IR": {DeletedBytes: 4 * gib, DeletedObjects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6},
	})
	out, first = deletionOf(t, d, deletionAt, e)
	_, again = deletionOf(t, d, deletionAt, e)
	assert.Equal(t, first, again)
	replayed, rep, err := planDeletion(out, d, deletionAt)
	require.NoError(t, err)
	assert.Empty(t, rep.Closed)
	assert.Equal(t, out, replayed)
}

// earlyDeletionOf is the early deletion booked for bytes in objects of e's
// class deleted at at.
func earlyDeletionOf(e AccrualEntry, bytes, objects int64, at time.Time) pricelist.Amount {
	return e.monthly(bytes, objects).Times(storageMonths(at, e.Start.AddDate(0, 0, e.MinDays)))
}

// TestPlanDeletion_TwoPrunesRacing: two prunes of one upload that ran at
// once each report the same 4 objects deleted and 6 left, since S3's
// DeleteObjects reports a key already gone as deleted. The second finds
// what is open already what it left, and closes nothing: the 4 GiB's
// minimum is booked once (#1913 review, I-1).
func TestPlanDeletion_TwoPrunesRacing(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	prune := partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"GLACIER_IR": {DeletedBytes: 4 * gib, DeletedObjects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6},
	})
	out, rep := deletionOf(t, prune, deletionAt, e)
	require.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(rep))
	out, rep, err := planDeletion(out, prune, deletionAt.Add(time.Minute))
	require.NoError(t, err)
	assert.Empty(t, rep.Closed)
	assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(rep))
	got := entryByID(t, out, e.ID)
	bytes, objects, _ := got.openSize()
	assert.Equal(t, [2]int64{6 * gib, 6}, [2]int64{bytes, objects})
	want := earlyDeletionOf(e, 4*gib, 4, deletionAt)
	assertAmount(t, want.ListCost, want.NetCost, got.earlyDeletionBooked(), "the 4 GiB's rest of the minimum, once")
}

// TestPlanDeletion_AfterAReconcileThatSawPart: a reconcile that listed the
// upload while a prune ran saw only part of it deleted, and corrected the
// entry to 8 GiB. The prune, recorded after, closes only the rest it
// deleted, 2 GiB, so the 4 GiB's minimum is booked once, in two parts
// (#1913 review, I-1).
func TestPlanDeletion_AfterAReconcileThatSawPart(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	reconciledAt := deletionAt.Add(-time.Minute)
	e.Closes = []AccrualClose{{ID: "rec", At: reconciledAt, StoredBytes: 2 * gib, Objects: 2, RemainingBytes: 8 * gib, RemainingObjects: 8, Reason: CloseReconcile}}
	out, rep := deletionOf(t, partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"GLACIER_IR": {DeletedBytes: 4 * gib, DeletedObjects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6},
	}), deletionAt, e)
	require.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(rep))
	c := rep.Closed[0]
	assert.Equal(t, [4]int64{2 * gib, 2, 6 * gib, 6}, [4]int64{c.DeletedBytes, c.DeletedObjects, c.RemainingBytes, c.RemainingObjects}, "the rest the reconcile didn't see")
	got := entryByID(t, out, e.ID)
	bytes, objects, _ := got.openSize()
	assert.Equal(t, [2]int64{6 * gib, 6}, [2]int64{bytes, objects})
	want := earlyDeletionOf(e, 2*gib, 2, reconciledAt).Plus(earlyDeletionOf(e, 2*gib, 2, deletionAt))
	assertAmount(t, want.ListCost, want.NetCost, got.earlyDeletionBooked(), "4 GiB's rest of the minimum, once")
}

// TestPlanDeletion_WholeAfterAReconcile: a whole deletion is S3 confirming
// nothing of the upload is left there, so it closes the entry whole
// whatever a reconcile measured, before or after it, or opened (#1913
// review, N3).
func TestPlanDeletion_WholeAfterAReconcile(t *testing.T) {
	for name, reconciledAt := range map[string]time.Time{
		"before": deletionAt.Add(-time.Minute), "at": deletionAt, "after": deletionAt.Add(time.Hour),
	} {
		t.Run("a reconcile "+name+" the deletion", func(t *testing.T) {
			e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
			e.Closes = []AccrualClose{{ID: "rec", At: reconciledAt, StoredBytes: 4 * gib, Objects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6, Reason: CloseReconcile}}
			out, rep := deletionOf(t, wholeDeletion(e.UploadID), deletionAt, e)
			require.Equal(t, []DeletionCode{DeletionClosed}, closedCodes(rep))
			assert.False(t, isOpen(t, out, e.ID))
		})
	}
	t.Run("an entry a reconcile opened after the deletion", func(t *testing.T) {
		e := locatedEntry("a", "p", config.StorageClassGlacierIR, 0, 6*gib, 6)
		e.Origin, e.Start, e.AccrueFrom = AccrualReconciled, deletionAt.Add(time.Hour), deletionAt.Add(time.Hour)
		out, rep := deletionOf(t, wholeDeletion(e.UploadID), deletionAt, e)
		require.Equal(t, []DeletionCode{DeletionClosed}, closedCodes(rep))
		assert.False(t, isOpen(t, out, e.ID))
	})
}

// TestPlanDeletion_NeverRaisesAnEntry: a deletion closes, in each
// dimension, what is open beyond what it left, and never raises what is
// open: a deletion that says more objects are left than the entry has open
// closes bytes only, and leaves the object count as it is. A rise is a
// reconcile's to correct.
func TestPlanDeletion_NeverRaisesAnEntry(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassStandard, 6*gib, 6*gib, 6)
	out, rep := deletionOf(t, partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"STANDARD": {DeletedBytes: gib, DeletedObjects: 1, RemainingBytes: 5 * gib, RemainingObjects: 7},
	}), deletionAt, e)
	require.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(rep))
	c := rep.Closed[0]
	assert.Equal(t, [4]int64{gib, 0, 5 * gib, 6}, [4]int64{c.DeletedBytes, c.DeletedObjects, c.RemainingBytes, c.RemainingObjects})
	got := entryByID(t, out, e.ID)
	bytes, objects, _ := got.openSize()
	assert.Equal(t, [2]int64{5 * gib, 6}, [2]int64{bytes, objects})
}

// TestPlanDeletion_ARawBasisEntry: an entry on its raw size (#1702), which
// no listing or deletion has measured, can't be compared with what a
// deletion gives in stored bytes, so it is closed as the deletion gives:
// the share of it deleted, and it accrues on what is left, measured.
// Compared, 10 GiB raw less 2 GiB stored left would close 8 GiB.
func TestPlanDeletion_ARawBasisEntry(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 0, 10)
	require.False(t, e.measured())
	out, rep := deletionOf(t, partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"GLACIER_IR": {DeletedBytes: gib, DeletedObjects: 1, RemainingBytes: 2 * gib, RemainingObjects: 9},
	}), deletionAt, e)
	require.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(rep))
	c := rep.Closed[0]
	assert.Equal(t, [4]int64{gib, 1, 2 * gib, 9}, [4]int64{c.DeletedBytes, c.DeletedObjects, c.RemainingBytes, c.RemainingObjects}, "as the deletion gives it")
	got := entryByID(t, out, e.ID)
	bytes, objects, _ := got.openSize()
	assert.Equal(t, [2]int64{2 * gib, 9}, [2]int64{bytes, objects}, "measured from the deletion on")
}

// TestPlanDeletion_LeavesWhatAReconcileOpenedAfter: an entry a reconcile
// opened at or after a partial deletion was measured from a listing that saw
// what the deletion left, so the deletion leaves it, even when the listing
// counted an object the deletion's count doesn't.
func TestPlanDeletion_LeavesWhatAReconcileOpenedAfter(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 0, 6*gib, 7)
	e.Origin, e.Start, e.AccrueFrom = AccrualReconciled, deletionAt.Add(time.Hour), deletionAt.Add(time.Hour)
	out, rep := deletionOf(t, partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"GLACIER_IR": {DeletedBytes: 4 * gib, DeletedObjects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6},
	}), deletionAt, e)
	assert.Empty(t, rep.Closed)
	assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(rep))
	assert.Empty(t, entryByID(t, out, e.ID).Closes)
}

// TestPlanDeletion_ZeroByteObjectsRemain: a prune that leaves only empty
// objects leaves the entry open on them, not closed whole (#1913 review,
// N2).
func TestPlanDeletion_ZeroByteObjectsRemain(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 3)
	out, rep := deletionOf(t, partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"STANDARD": {DeletedBytes: gib, DeletedObjects: 1, RemainingBytes: 0, RemainingObjects: 2},
	}), deletionAt, e)
	require.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(rep))
	got := entryByID(t, out, e.ID)
	bytes, objects, open := got.openSize()
	require.True(t, open, "two empty objects are still stored")
	assert.Equal(t, [2]int64{0, 2}, [2]int64{bytes, objects})
}

// TestPlanDeletion_OnlyEmptyObjects: a prune of empty objects alone deletes
// no bytes, but objects, so it closes them, and the entry accrues on the
// object it left: a class billed per object prices it on that one (#1913
// review, round 3).
func TestPlanDeletion_OnlyEmptyObjects(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 3)
	require.True(t, e.measured())
	out, rep := deletionOf(t, partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"STANDARD": {DeletedBytes: 0, DeletedObjects: 2, RemainingBytes: gib, RemainingObjects: 1},
	}), deletionAt, e)
	require.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(rep))
	assert.Empty(t, rep.Skipped)
	c := rep.Closed[0]
	assert.Equal(t, [4]int64{0, 2, gib, 1}, [4]int64{c.DeletedBytes, c.DeletedObjects, c.RemainingBytes, c.RemainingObjects})
	got := entryByID(t, out, e.ID)
	bytes, objects, open := got.openSize()
	require.True(t, open)
	assert.Equal(t, [2]int64{gib, 1}, [2]int64{bytes, objects})
}

// TestPlanDeletion_Refuses: what a deletion must give, refused before it
// plans anything.
func TestPlanDeletion_Refuses(t *testing.T) {
	ok := wholeDeletion("up-a")
	for name, tc := range map[string]struct {
		d   func(AccrualDeletion) AccrualDeletion
		at  time.Time
		err string
	}{
		"no upload ID":       {func(d AccrualDeletion) AccrualDeletion { d.UploadID = ""; return d }, deletionAt, "no upload ID"},
		"no location":        {func(d AccrualDeletion) AccrualDeletion { d.Location = ""; return d }, deletionAt, "no location"},
		"a location not s3":  {func(d AccrualDeletion) AccrualDeletion { d.Location = "b/p"; return d }, deletionAt, "is not an s3://bucket/prefix"},
		"reconcile's reason": {func(d AccrualDeletion) AccrualDeletion { d.Reason = CloseReconcile; return d }, deletionAt, "isn't a reason a deletion closes for"},
		"no reason":          {func(d AccrualDeletion) AccrualDeletion { d.Reason = ""; return d }, deletionAt, "isn't a reason a deletion closes for"},
		"whole, with classes": {func(d AccrualDeletion) AccrualDeletion {
			d.Classes = map[string]DeletedClass{"STANDARD": {DeletedObjects: 1}}
			return d
		}, deletionAt, "a whole deletion gives no classes"},
		"nothing deleted": {func(d AccrualDeletion) AccrualDeletion { d.Whole = false; return d }, deletionAt, "it deleted nothing"},
		"a class with nothing deleted": {func(d AccrualDeletion) AccrualDeletion {
			d.Whole, d.Classes = false, map[string]DeletedClass{"STANDARD": {RemainingBytes: 1, RemainingObjects: 1}}
			return d
		}, deletionAt, "nothing deleted"},
		"a negative size": {func(d AccrualDeletion) AccrualDeletion {
			d.Whole, d.Classes = false, map[string]DeletedClass{"STANDARD": {DeletedBytes: 1, DeletedObjects: 1, RemainingBytes: -1}}
			return d
		}, deletionAt, "negative size"},
		"a class twice": {func(d AccrualDeletion) AccrualDeletion {
			d.Whole, d.Classes = false, map[string]DeletedClass{"GLACIER_IR": {DeletedObjects: 1}, "glacier-ir": {DeletedObjects: 1}}
			return d
		}, deletionAt, "is given twice"},
		"no time": {func(d AccrualDeletion) AccrualDeletion { return d }, time.Time{}, "no time"},
	} {
		t.Run(name, func(t *testing.T) {
			e := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
			_, _, err := planDeletion(AccrualLedger{Entries: []AccrualEntry{e}}, tc.d(ok), tc.at)
			assert.ErrorContains(t, err, tc.err)
		})
	}
}

// TestDeletionCodes_AreStable pins the codes a deletion reports, which a
// script reads.
func TestDeletionCodes_AreStable(t *testing.T) {
	assert.Equal(t, []string{"closed", "partial", "elsewhere", "ambiguous", "mixed_projects", "bad_location", "measured"}, []string{
		string(DeletionClosed), string(DeletionPartial), string(DeletionElsewhere), string(DeletionAmbiguous),
		string(DeletionMixedProjects), string(DeletionBadLocation), string(DeletionMeasured),
	})
}
