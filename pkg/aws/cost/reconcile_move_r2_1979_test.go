package cost

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1979 review, round 2. S3 bills a moved object at its old location until
// the move deletes it there, once it is copied, with the rest of that
// class's minimum, and at its new location from the copy, with a fresh
// minimum. Round 1 closed the old entries and opened the new one at the
// snapshot, so the ledger never counted the copy's storage between the copy
// and the snapshot: within the old minimum, or into a dearer class, a copy
// 30 days before the snapshot was counted 4-8% low. And a move of one
// project's entries adopted every class of the data where the upload is
// now, so another project's share was booked to it, and that project's
// entries were then closed as gone.

// movedUploadAt is an upload stored with a final manifest, its data copied
// there from first to last.
func movedUploadAt(data map[string]ListedClass, first, last time.Time) ListedUpload {
	return ListedUpload{Data: datedAt(data, first, last), Manifest: true, Newest: last}
}

// movedFrom is testLocation, listing nothing of "up-a", and movedTo, in
// movedRegion, listing u as "up-a".
func movedFrom(u ListedUpload) []ReconcileListing {
	return []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{}),
		{Location: movedTo, Region: movedRegion, Uploads: map[string]ListedUpload{"up-a": u}},
	}
}

// daysBefore is n days before the snapshot.
func daysBefore(n int) time.Time {
	return reconcileAt.Add(-time.Duration(n) * 24 * time.Hour)
}

// TestPlanReconcile_AMoveIsBookedAsS3BillsIt: "a", GLACIER_IR at
// testLocation, was copied to movedTo, and deleted here once copied, as a
// move does. A run of p with --adopt closes "a" when the move ended, the
// latest LastModified of the data at movedTo, booking the rest of its
// minimum from then, and opens the data there from the earliest. For an
// upload of one object both are the copy, so over a year the ledger counts
// what S3 bills: with "a" within its minimum at the copy or past it, the
// copy within its own at the snapshot or past it, and into a dearer class.
// Where a snapshot the ledger holds (a re-pricing, or a correction) saw "a"
// stored after the copy, "a" is closed there instead, as S3 bills it if it
// was deleted then. Round 1 closed "a", and opened the copy, at the
// snapshot.
func TestPlanReconcile_AMoveIsBookedAsS3BillsIt(t *testing.T) {
	horizon := reconcileAt.AddDate(1, 0, 0)
	gir, ia := config.StorageClassGlacierIR, config.StorageClassStandardIA
	for _, tc := range []struct {
		name          string
		gibs          int64               // what "a" stores, a GiB an object
		class         config.StorageClass // where it was copied to
		start, copied time.Time
		// seen records on a a snapshot that saw it after the copy, and
		// returns when; nil for none.
		seen func(a *AccrualEntry) time.Time
	}{
		{name: "within its minimum at the copy, and the copy within its own at the snapshot", gibs: 1, class: gir,
			start: daysBefore(40), copied: daysBefore(30)},
		{name: "within its minimum at the copy, and the copy past its own at the snapshot", gibs: 1, class: gir,
			start: daysBefore(110), copied: daysBefore(100)},
		{name: "past its minimum at the copy, and the copy within its own at the snapshot", gibs: 1, class: gir,
			start: daysBefore(150), copied: daysBefore(30)},
		{name: "past its minimum at the copy, and the copy past its own at the snapshot", gibs: 1, class: gir,
			start: daysBefore(220), copied: daysBefore(100)},
		{name: "into a dearer class", gibs: 1, class: ia, start: daysBefore(40), copied: daysBefore(30)},
		{name: "a re-pricing saw it after the copy", gibs: 1, class: gir, start: daysBefore(40), copied: daysBefore(30),
			seen: func(a *AccrualEntry) time.Time {
				rate := a.Rate
				rate.Source = RateLive
				a.Repricings = []AccrualRepricing{{ID: "seen", At: daysBefore(25), Rate: rate}}
				return daysBefore(25)
			}},
		{name: "a correction saw it after the copy", gibs: 2, class: gir, start: daysBefore(40), copied: daysBefore(30),
			seen: func(a *AccrualEntry) time.Time {
				a.Closes = []AccrualClose{{ID: "seen", At: daysBefore(25), StoredBytes: gib, Objects: 1,
					RemainingBytes: gib, RemainingObjects: 1, Reason: CloseReconcile}}
				return daysBefore(25)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := locatedEntry("a", "p", gir, tc.gibs*gib, tc.gibs*gib, tc.gibs)
			a.Start, a.AccrueFrom = tc.start, tc.start
			deleted := tc.copied
			if tc.seen != nil {
				deleted = tc.seen(&a)
			}
			listings := movedFrom(movedUploadAt(dataIn(string(tc.class), gib, 1), tc.copied, tc.copied))
			out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
			require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
			closed, opened := rep.Changes[0], rep.Changes[1]
			assert.Equal(t, deleted, closed.At, "closed when the move ended, or when a later snapshot saw it")
			closedA := entryByID(t, out, "a")
			end, ok := closedA.ClosedAt()
			require.True(t, ok, "a is closed")
			assert.Equal(t, deleted, end)
			o := movedOpened(out)
			require.Len(t, o, 1)
			assert.Equal(t, tc.class, o[0].Class)
			assert.Equal(t, tc.copied, o[0].Start, "opened from the copy")
			assert.Equal(t, tc.copied, opened.At)

			s3 := a.monthly(a.StoredBytes, a.Objects).Times(storageMonths(tc.start, latest(deleted, a.minimumEnd()))).
				Plus(o[0].monthly(gib, 1).Times(storageMonths(tc.copied, latest(horizon, o[0].minimumEnd()))))
			assertAmount(t, s3.ListCost, s3.NetCost, out.TotalCost(tc.start, horizon).Total(), "what S3 bills the move")
		})
	}
}

// TestPlanReconcile_AMoveErrsHighByAtMostTheMove: "a", 2 GiB of GLACIER_IR
// in two objects past its minimum, was moved into STANDARD_IA, a dearer
// class, over ten days: one object copied, and deleted here, 40 days before
// the snapshot, the other 30. The ledger closes "a" when the move ended and
// opens the copy from when it began, so it counts each object at the
// location it wasn't at for the rest of the move: high by the old class's
// rate for one object over the ten days, and the new class's for the
// other. That is within the dearer class's rate over the move, for all of
// the upload, which bounds it. The old class's rate alone doesn't.
func TestPlanReconcile_AMoveErrsHighByAtMostTheMove(t *testing.T) {
	first, last := daysBefore(40), daysBefore(30)
	horizon := reconcileAt.AddDate(1, 0, 0)
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, 2*gib, 2*gib, 2)
	a.Start = first.AddDate(0, 0, -120)
	a.AccrueFrom = a.Start
	listings := movedFrom(movedUploadAt(dataIn("STANDARD_IA", 2*gib, 2), first, last))
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	o := movedOpened(out)
	require.Len(t, o, 1)
	old, dearer := a.monthly(gib, 1), o[0].monthly(gib, 1) // a month of one object, in each class
	require.Greater(t, dearer.ListCost, old.ListCost)
	s3 := old.Times(storageMonths(a.Start, first) + storageMonths(a.Start, last)).
		Plus(dearer.Times(storageMonths(first, horizon) + storageMonths(last, horizon)))
	over := out.TotalCost(a.Start, horizon).Total().ListCost - s3.ListCost
	move := storageMonths(first, last)
	assert.InDelta(t, (old.ListCost+dearer.ListCost)*move, over, 1e-12, "each object, at the location it wasn't at, for the rest of the move")
	assert.LessOrEqual(t, over, 2*dearer.ListCost*move+1e-12, "within the dearer class's rate over the move")
	assert.Greater(t, over, 2*old.ListCost*move, "past the old class's rate over the move")
}

// TestPlanReconcile_AMoveIsDatedByItsData: a move's close is dated by the
// data at movedTo alone, and never past the snapshot. A final manifest
// written there after the copy doesn't date it, since the entries count
// data, not the manifest; and a re-pricing that a later snapshot saved,
// which saw "a" stored after this one, closes it at this snapshot, as the
// rest of the run is dated.
func TestPlanReconcile_AMoveIsDatedByItsData(t *testing.T) {
	copied := daysBefore(30)
	for _, tc := range []struct {
		name     string
		newest   time.Time // the upload's latest LastModified at movedTo
		seen     time.Time // a re-pricing of "a" after the copy; zero for none
		closedAt time.Time
	}{
		{name: "a manifest written after the copy", newest: daysBefore(5), closedAt: copied},
		{name: "seen by a later snapshot", newest: copied, seen: reconcileAt.Add(24 * time.Hour), closedAt: reconcileAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			a.Start, a.AccrueFrom = daysBefore(40), daysBefore(40)
			if !tc.seen.IsZero() {
				rate := a.Rate
				rate.Source = RateLive
				a.Repricings = []AccrualRepricing{{ID: "later", At: tc.seen, Rate: rate}}
			}
			u := movedUploadAt(dataIn("GLACIER_IR", gib, 1), copied, copied)
			u.Newest = tc.newest
			out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: movedFrom(u)}, a)
			require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
			assert.Equal(t, tc.closedAt, rep.Changes[0].At, "closed when the move ended, by its data, and not past the snapshot")
			closedA := entryByID(t, out, "a")
			end, ok := closedA.ClosedAt()
			require.True(t, ok, "a is closed")
			assert.Equal(t, tc.closedAt, end)
			assert.Equal(t, copied, rep.Changes[1].At, "opened from the first copy")
		})
	}
}

// TestPlanReconcile_AMovesViewIsTheSnapshots: p's "a" is at testLocation,
// where none of "up-a" is now, and p's "b" at movedTo, in STANDARD, where
// "up-a" is now GLACIER_IR. b knows the upload is at movedTo, so a's data is
// gone, not moved there, and the GLACIER_IR there is b's in another class
// (class_opened). That holds in either order of the listings: where each
// upload may have been moved is decided before any group is reconciled.
// Decided as each group was reached, with movedTo's group first, b was
// already closed (class_closed), so a was moved to movedTo, and the data
// there adopted a second time.
func TestPlanReconcile_AMovesViewIsTheSnapshots(t *testing.T) {
	copied := daysBefore(30)
	there := listingAt(movedTo, map[string]ListedUpload{"up-a": movedUploadAt(dataIn("GLACIER_IR", 2*gib, 2), copied, copied)})
	here := listingAt(testLocation, map[string]ListedUpload{})
	for name, listings := range map[string][]ReconcileListing{
		"its old location first": {here, there},
		"its new location first": {there, here},
	} {
		t.Run(name, func(t *testing.T) {
			a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			b := locatedEntry("b", "p", config.StorageClassStandard, gib, gib, 1)
			b.UploadID, b.Location = "up-a", movedTo
			out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, b)
			var got []string
			for _, c := range rep.Changes {
				got = append(got, fmt.Sprintf("%s %s %s %d", c.Code, c.Location, c.Class, c.FromBytes+c.ToBytes))
			}
			assert.ElementsMatch(t, []string{
				fmt.Sprintf("%s %s %s %d", ReconcileGone, testLocation, config.StorageClassGlacierIR, gib),
				fmt.Sprintf("%s %s %s %d", ReconcileClassClosed, movedTo, config.StorageClassStandard, gib),
				fmt.Sprintf("%s %s %s %d", ReconcileClassOpened, movedTo, config.StorageClassGlacierIR, 2*gib),
			}, got, "a gone, b in another class there, and that data opened once")
			assert.Len(t, movedOpened(out), 1, "the data there, opened once")
		})
	}
}

// TestPlanReconcile_AMoveWaitsForItsTimes: a listing that gives no time
// the data at movedTo was stored can't date the move, so it books none:
// "a" stays moved, naming why. Dated at the snapshot, as round 1 did, it
// counted the copy low.
func TestPlanReconcile_AMoveWaitsForItsTimes(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	listings := movedFrom(ListedUpload{Data: dataIn("GLACIER_IR", gib, 1), Manifest: true, Newest: recordedAt})
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
	assert.Empty(t, rep.Changes)
	assert.Empty(t, entryByID(t, out, "a").Closes)
	require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
	assert.Contains(t, rep.Skipped[0].Reason, `the data under "`+movedTo+`" isn't adopted: its listing gives no time it was stored, so when it was moved can't be told`)
}

// TestPlanReconcile_AMoveBeforeTheSettledMonths: "a" was moved on 20
// November, and its project's accrual is settled into its digest through 1
// February, where a settlement on the snapshot's day folds it to. The
// digest holds "a"'s storage to there, which no close takes back, so "a" is
// closed there, where its settled accrual ends: the ledger counts it high
// by its rate from the move's end to there. The copy is still counted from
// the copy.
func TestPlanReconcile_AMoveBeforeTheSettledMonths(t *testing.T) {
	start, copied, horizon := day(2026, 8, 1), day(2026, 11, 20), day(2028, 3, 1)
	boundary := SettlementBoundary(reconcileAt)
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	a.Start, a.AccrueFrom = start, start
	settled, err := AccrualLedger{Entries: []AccrualEntry{a}}.Settle(boundary, reconcileAt)
	require.NoError(t, err)
	listings := movedFrom(movedUploadAt(dataIn("GLACIER_IR", gib, 1), copied, copied))
	out, rep, err := planReconcile(settled, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt, Listings: listings}, testOpen, nil)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, boundary, rep.Changes[0].At, "closed where its settled accrual ends")
	assert.Equal(t, copied, rep.Changes[1].At)
	o := movedOpened(out)
	require.Len(t, o, 1)
	s3 := a.monthly(gib, 1).Times(storageMonths(start, copied)).Plus(o[0].monthly(gib, 1).Times(storageMonths(copied, horizon)))
	over := out.TotalCost(start, horizon).Total().ListCost - s3.ListCost
	assert.InDelta(t, a.monthly(gib, 1).ListCost*storageMonths(copied, boundary), over, 1e-12, "a's rate, from the move's end to the boundary")
}

// twoProjectsAt is "up-a"'s entries at testLocation: "a", 1 GiB of
// STANDARD in project p, and "q1", 1 GiB of GLACIER in project q.
func twoProjectsAt() []AccrualEntry {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	q1 := locatedEntry("q1", "q", config.StorageClassGlacier, gib, gib, 1)
	q1.UploadID = "up-a"
	return []AccrualEntry{a, q1}
}

// skipOf is rep's skip of entry id, or nil.
func skipOf(rep ReconcileReport, id string) *ReconcileSkip {
	for i := range rep.Skipped {
		if rep.Skipped[i].EntryID == id {
			return &rep.Skipped[i]
		}
	}
	return nil
}

// TestPlanReconcile_TwoProjectsEachMoveTheirOwn: "up-a" was moved from
// testLocation, where p's "a" (STANDARD) and q's "q1" (GLACIER) are
// recorded, to movedTo, in the same classes. p's run with --adopt closes
// "a" and adopts the STANDARD GiB alone. The GLACIER one is q1's, by its
// class, so it is reported, naming the run that moves it. After that, every
// run sees q1 moved, not gone, though p's new entry is recorded at movedTo,
// and none opens the GLACIER GiB in p (class_opened). q's run with --adopt
// then moves q1. Round 1's p run adopted both GiB into p, and q's next run
// closed q1 as gone, so q's spend moved to p.
func TestPlanReconcile_TwoProjectsEachMoveTheirOwn(t *testing.T) {
	copied := daysBefore(30)
	both := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	listings := movedFrom(movedUploadAt(both, copied, copied))
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, twoProjectsAt()...)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, "a", rep.Changes[0].EntryID)
	assert.Equal(t, config.StorageClassStandard, rep.Changes[1].Class)
	assert.Equal(t, "p", rep.Changes[1].Project)
	assert.Empty(t, entryByID(t, out, "q1").Closes, "q's entry isn't p's to change")
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, movedTo, rep.Untracked[0].Location)
	assert.Equal(t, dataIn("GLACIER", gib, 1), undated(rep.Untracked[0].Data))
	assert.Contains(t, rep.Untracked[0].Reason, `entry "q1" (project "q"`)
	assert.Contains(t, rep.Untracked[0].Reason, `budget reconcile "q" --adopt`)

	next := reconcileAt.Add(24 * time.Hour)
	for _, run := range []ReconcileRequest{{Project: "q"}, {}, {Project: "p"}, {Project: "p", Adopt: true}} {
		t.Run(fmt.Sprintf("then a run of project %q, adopt %v", run.Project, run.Adopt), func(t *testing.T) {
			run.At, run.Listings = next, listings
			later, rep, err := planReconcile(out, run, testOpen, nil)
			require.NoError(t, err)
			assert.Empty(t, rep.Changes, "q1 isn't gone, and the GLACIER GiB isn't opened in p")
			assert.Empty(t, entryByID(t, later, "q1").Closes)
			if run.Project != "p" {
				s := skipOf(rep, "q1")
				require.NotNil(t, s, "q1 is reported")
				assert.Equal(t, ReconcileMoved, s.Code)
				assert.Equal(t, `its upload is stored under "`+movedTo+`", not under "`+testLocation+`", where it is recorded: `+movedCovered("q"), s.Reason,
					"q1 counts the data there that no entry there stands for")
			}
			if run.Project != "q" {
				require.Len(t, rep.Untracked, 1, "the GLACIER GiB is reported where p's entry stands for the STANDARD one")
				assert.Equal(t, dataIn("GLACIER", gib, 1), undated(rep.Untracked[0].Data))
				assert.Contains(t, rep.Untracked[0].Reason, `budget reconcile "q" --adopt`)
			}
		})
	}

	moved, rep, err := planReconcile(out, ReconcileRequest{Project: "q", Adopt: true, At: next, Listings: listings}, testOpen, nil)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, "q1", rep.Changes[0].EntryID)
	assert.Equal(t, copied, rep.Changes[0].At)
	assert.Equal(t, config.StorageClassGlacier, rep.Changes[1].Class)
	assert.Equal(t, "q", rep.Changes[1].Project)
	assert.Empty(t, rep.Untracked)
	classes := map[string]config.StorageClass{}
	for _, e := range movedOpened(moved) {
		classes[e.Project] = e.Class
		assert.Equal(t, copied, e.Start, "%s's opened from the copy", e.Project)
	}
	assert.Equal(t, map[string]config.StorageClass{"p": config.StorageClassStandard, "q": config.StorageClassGlacier}, classes,
		"each project's share is its own")
}

// TestPlanReconcile_AMovedClassChangeAmongProjects: "up-a" was moved from
// testLocation, where p's "a" (STANDARD) and q's "q1" (GLACIER) are
// recorded, into DEEP_ARCHIVE at movedTo. Whose it is can't be told by its
// class, so no run books it: each project's entry stays moved, naming why,
// and the data is reported mixed_projects, naming both. Where p's STANDARD
// GiB is there still, beside a GiB of DEEP_ARCHIVE, p's run books its own,
// and reports the DEEP_ARCHIVE GiB; q's books nothing. Round 1's p run
// adopted all of it into p.
func TestPlanReconcile_AMovedClassChangeAmongProjects(t *testing.T) {
	copied := daysBefore(30)
	t.Run("all of it", func(t *testing.T) {
		listings := movedFrom(movedUploadAt(dataIn("DEEP_ARCHIVE", 2*gib, 2), copied, copied))
		for _, tc := range []struct{ project, entry, class string }{{"p", "a", "STANDARD"}, {"q", "q1", "GLACIER"}} {
			out, rep := planOf(t, ReconcileRequest{Project: tc.project, Adopt: true, Listings: listings}, twoProjectsAt()...)
			assert.Empty(t, rep.Changes, tc.project)
			assert.Empty(t, entryByID(t, out, tc.entry).Closes, tc.project)
			require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep), tc.project)
			assert.Contains(t, rep.Skipped[0].Reason, fmt.Sprintf(`the data under %q isn't adopted: its upload's entries are in more than one project ("p", "q"), `+
				`and none of its data there is in %q`, movedTo, tc.class))
			require.Len(t, rep.Untracked, 1, tc.project)
			assert.Equal(t, ReconcileMixedProjects, rep.Untracked[0].Code)
			assert.Equal(t, dataIn("DEEP_ARCHIVE", 2*gib, 2), undated(rep.Untracked[0].Data))
			assert.Contains(t, rep.Untracked[0].Reason, `("p", "q")`)
		}
	})
	t.Run("part of it", func(t *testing.T) {
		listings := movedFrom(movedUploadAt(map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "DEEP_ARCHIVE": {Bytes: gib, Objects: 1}}, copied, copied))
		out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, twoProjectsAt()...)
		require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
		assert.Equal(t, config.StorageClassStandard, rep.Changes[1].Class)
		require.Len(t, rep.Untracked, 1)
		assert.Equal(t, ReconcileMixedProjects, rep.Untracked[0].Code)
		assert.Equal(t, dataIn("DEEP_ARCHIVE", gib, 1), undated(rep.Untracked[0].Data))

		later, rep, err := planReconcile(out, ReconcileRequest{Project: "q", Adopt: true, At: reconcileAt.Add(24 * time.Hour), Listings: listings}, testOpen, nil)
		require.NoError(t, err)
		assert.Empty(t, rep.Changes)
		assert.Empty(t, entryByID(t, later, "q1").Closes)
		require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
		assert.Contains(t, rep.Skipped[0].Reason, `none of its data there is in "GLACIER"`)
	})
	// p's entry "pm" stands for its share at movedTo, but none of that is in
	// its class there now: all of "up-a" there is GLACIER, as a lifecycle
	// rule leaves it. q1 may stand for a GiB of it, and so may pm, so q's
	// run doesn't adopt any, and p's doesn't open any (class_opened); nor
	// does p's close pm (class_closed), which would leave its share to q's
	// next run, or to no one. Round 1 closed q1 as gone, since pm's entry
	// sites movedTo, and p's run opened all of it in p.
	t.Run("a class change where one project's share is now", func(t *testing.T) {
		pm := locatedEntry("pm", "p", config.StorageClassStandard, gib, gib, 1)
		pm.UploadID, pm.Location = "up-a", movedTo
		entries := []AccrualEntry{twoProjectsAt()[1], pm}
		listings := movedFrom(movedUploadAt(dataIn("GLACIER", 2*gib, 2), copied, copied))

		out, rep := planOf(t, ReconcileRequest{Project: "q", Adopt: true, Listings: listings}, entries...)
		assert.Empty(t, rep.Changes)
		assert.Empty(t, entryByID(t, out, "q1").Closes)
		require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
		assert.Contains(t, rep.Skipped[0].Reason, `entries of "p", "q" may each stand for its data there in "GLACIER"`)

		// pm may stand for any class there, so the GLACIER is no one
		// project's: q's run above doesn't book it, nor does any run, and
		// the reason says pm stays open while it is listed so, naming no
		// run, since none books it (#1979 review, round 3, point 4). Round
		// 3's first pass named q's run, which refuses it.
		for _, run := range []ReconcileRequest{{Project: "p", Adopt: true}, {Project: "p"}, {}} {
			run.Listings = listings
			out, rep = planOf(t, run, entries...)
			assert.Empty(t, rep.Changes, "pm isn't closed, and nothing is opened in p")
			assert.Empty(t, entryByID(t, out, "pm").Closes)
			s := skipOf(rep, "pm")
			require.NotNil(t, s)
			assert.Equal(t, ReconcileMixedProjects, s.Code)
			assert.Equal(t, `none of its upload's data here is in "STANDARD" now, and its upload's data here in "GLACIER", which none of its `+
				`entries here is in, may be what entries of "p", "q" stand for, so whether its data is in another class now can't be told, `+
				`and no run books that data, which is no one project's by its class: it stays open, counted at its recorded rate, which `+
				`errs high where a lifecycle rule moved its data into a colder class, as one does, and low where a copy moved it into a `+
				`dearer one, for as long as that data is listed here so. Where its data is another project's now, re-attributing it by hand `+
				`ends the hold, and that project's next run books the data here: budget entry reattribute "p" --to PROJECT --upload "up-a" `+
				`--location "s3://m/x" --class "STANDARD" --at TIME --note TEXT, PROJECT being that project (of "q"), and TIME when its data `+
				`became that project's`, s.Reason,
				"the hold persists, and the reason names the way out by hand (#2036)")
			assert.NotContains(t, s.Reason, "budget reconcile", "no run books it")
			require.Len(t, rep.Untracked, 1)
			assert.Equal(t, ReconcileMixedProjects, rep.Untracked[0].Code)
			assert.Equal(t, dataIn("GLACIER", 2*gib, 2), undated(rep.Untracked[0].Data))
			assert.Contains(t, rep.Untracked[0].Reason, `entries of "p", "q" may each stand for its data here in "GLACIER"`)
		}
	})
}

// TestPlanReconcile_AMoveToTwoLocations (#1979 review, round 2, decision 3
// and G8): "a" was moved to movedTo and to s3://n/x, both listed. S3 bills
// both copies, so the move closes "a" once and adopts the data at each. But
// while the data at s3://n/x, the second in order, can't be adopted yet (no
// final manifest, or stored within --min-age), the move books nothing, and
// nothing is opened there. Checking the first location alone (mutant G8)
// opened it. Nor is the data at movedTo adopted while the move waits, with
// or without --adopt: "a" counts it, once, and the run that can adopt the
// data at s3://n/x books the move, dated from the copies. Adopting it as
// untracked counted it twice, beside "a" (round 3), or, closing "a" in its
// place (round 4's first cut), booked part of the move from the snapshot
// (round 4, G8 decision).
func TestPlanReconcile_AMoveToTwoLocations(t *testing.T) {
	const n = "s3://n/x"
	copied := daysBefore(30)
	later := daysBefore(20) // the copy to s3://n/x, the second in order
	listings := func(manifest bool) []ReconcileListing {
		there := movedUploadAt(dataIn("GLACIER_IR", gib, 1), copied, copied)
		second := movedUploadAt(dataIn("GLACIER_IR", gib, 1), later, later)
		second.Manifest = manifest
		return append(movedFrom(there), listingAt(n, map[string]ListedUpload{"up-a": second}))
	}
	recent := func() []ReconcileListing {
		l := listings(true)
		u := l[2].Uploads["up-a"]
		u.Newest = reconcileAt.Add(-time.Minute)
		l[2].Uploads["up-a"] = u
		return l
	}
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	t.Run("both adoptable", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings(true)}, a)
		require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened, ReconcileMovedOpened}, codesOf(rep))
		assert.Len(t, entryByID(t, out, "a").Closes, 1, "closed once")
		assert.Equal(t, later, rep.Changes[0].At, "closed when the last copy, at either location, was made")
		assert.Equal(t, movedTo, rep.Changes[1].Location)
		assert.Equal(t, copied, rep.Changes[1].At, "each opened from its own copy")
		assert.Equal(t, n, rep.Changes[2].Location)
		assert.Equal(t, later, rep.Changes[2].At, "each opened from its own copy")
	})
	for name, tc := range map[string]struct {
		listings []ReconcileListing
		why      string
	}{
		"the second with no final manifest":  {listings(false), "it has no final manifest: an upload still running, or interrupted, records itself when it completes"},
		"the second stored within --min-age": {recent(), "it was stored within 15m0s of the snapshot, and its upload may be recording it now; reconcile it again later"},
	} {
		t.Run(name, func(t *testing.T) {
			waiting := `waits for its upload's data under "` + n + `", which isn't adopted yet: ` + tc.why
			for _, adopt := range []bool{true, false} {
				out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: adopt, Listings: tc.listings, MinAge: DefaultReconcileMinAge}, a)
				assert.Empty(t, rep.Changes, "adopt %v: nothing is booked while the move waits", adopt)
				assert.Empty(t, entryByID(t, out, "a").Closes, "adopt %v: a counts the data at %s, once", adopt, movedTo)
				require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep), "adopt %v", adopt)
				assert.Contains(t, rep.Skipped[0].Reason, `the data under "`+n+`" isn't adopted: `+tc.why, "adopt %v", adopt)
				assert.NotContains(t, rep.Skipped[0].Reason, "--adopt", "adopt %v", adopt)
				if !adopt {
					assert.Contains(t, rep.Skipped[0].Reason, "its move isn't booked yet: ", "it waits; it isn't refused for good")
				}
				var there, waitedOn *ReconcileUntrackedData
				for i := range rep.Untracked {
					switch rep.Untracked[i].Location {
					case movedTo:
						there = &rep.Untracked[i]
					case n:
						waitedOn = &rep.Untracked[i]
					}
				}
				require.NotNil(t, there, "adopt %v: the data at %s is reported", adopt, movedTo)
				assert.Equal(t, ReconcileMoved, there.Code, "adopt %v", adopt)
				assert.Contains(t, there.Reason, waiting, "adopt %v: it names what the move waits for", adopt)
				assert.Contains(t, there.Reason, `entry "a"`, "adopt %v", adopt)
				require.NotNil(t, waitedOn, "adopt %v: the data at %s is reported", adopt, n)
				assert.NotEqual(t, ReconcileMoved, waitedOn.Code, "adopt %v: the data waited for doesn't wait for itself", adopt)
				assert.NotContains(t, waitedOn.Reason, "waits for", "adopt %v", adopt)
				if !adopt {
					continue
				}
				// Once the data there can be adopted, the next run books the
				// whole move, dated from the copies, as if it hadn't waited.
				out, rep = planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings(true), At: reconcileAt.Add(24 * time.Hour)}, out.Entries...)
				require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened, ReconcileMovedOpened}, codesOf(rep))
				closedA := entryByID(t, out, "a")
				end, ok := closedA.ClosedAt()
				require.True(t, ok)
				assert.Equal(t, later, end, "closed when the last copy was made")
				assert.Equal(t, copied, rep.Changes[1].At)
				assert.Equal(t, later, rep.Changes[2].At)
			}
		})
	}
}

// TestPlanReconcile_AMoveToDifferentLocationsWaits: p's entries of "up-a"
// are at testLocation ("a") and at s3://c/p ("a2", beside q's "q2"). q's
// entry at movedTo doesn't stand for the STANDARD GiB there, so "a" may
// have been moved there or to s3://n/x, but the entries at s3://c/p only to
// s3://n/x, since q's entries know movedTo. Which data is whose can't be
// told, so the move books nothing, and the reason says so.
func TestPlanReconcile_AMoveToDifferentLocationsWaits(t *testing.T) {
	const c, n = "s3://c/p", "s3://n/x"
	copied := daysBefore(30)
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	a2 := locatedEntry("a2", "p", config.StorageClassStandard, gib, gib, 1)
	a2.UploadID, a2.Location = "up-a", c
	q2 := locatedEntry("q2", "q", config.StorageClassGlacier, gib, gib, 1)
	q2.UploadID, q2.Location = "up-a", c
	qm := locatedEntry("qm", "q", config.StorageClassGlacier, gib, gib, 1)
	qm.UploadID, qm.Location = "up-a", movedTo
	both := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	listings := []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{}),
		listingAt(c, map[string]ListedUpload{}),
		listingAt(movedTo, map[string]ListedUpload{"up-a": movedUploadAt(both, copied, copied)}),
		listingAt(n, map[string]ListedUpload{"up-a": movedUploadAt(dataIn("STANDARD", gib, 1), copied, copied)}),
	}
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, a2, q2, qm)
	for _, ch := range rep.Changes {
		assert.NotEqual(t, ReconcileMovedClosed, ch.Code)
		assert.NotEqual(t, ReconcileMovedOpened, ch.Code)
	}
	for _, id := range []string{"a", "a2"} {
		assert.Empty(t, entryByID(t, out, id).Closes, id)
		s := skipOf(rep, id)
		require.NotNil(t, s, id)
		assert.Equal(t, ReconcileMoved, s.Code, id)
		assert.Contains(t, s.Reason, `its open entries under "`+testLocation+`", "`+c+`" may have been moved to different locations listed`, id)
	}
}
