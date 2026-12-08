package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1979 review, round 4. A copy made by S3 Replication of closed entries in
// more than one project is attributed by class, and where it can't be, it is
// reported, every run, as counted by no project, with what that leaves out
// (F4). A second-generation replica, as old as its entry to the second, is
// still a replica (F5, R1), and a raw-priced entry with fewer objects in its
// class may stand for data in another (R14). A move no run can book doesn't
// name a run that books it (F6). A moved entry whose data a run adopts in
// its place is closed then, not left beside it (F3).

// openClasses is the project and class of each of out's open entries.
func openClasses(out AccrualLedger) []string {
	var open []string
	for i := range out.Entries {
		if _, _, ok := out.Entries[i].openSize(); ok {
			open = append(open, out.Entries[i].Project+":"+out.Entries[i].listedClass())
		}
	}
	return open
}

// untrackedIn is rep's untracked data in class, or nil.
func untrackedIn(rep ReconcileReport, class string) *ReconcileUntrackedData {
	for i := range rep.Untracked {
		if _, ok := rep.Untracked[i].Data[class]; ok {
			return &rep.Untracked[i]
		}
	}
	return nil
}

// TestPlanReconcile_AMovedEntryClosesWhenItsDataIsAdopted (F3): p's "a", a
// GiB of STANDARD at testLocation, was moved to movedTo, which holds a GiB
// of STANDARD and a GiB of GLACIER; s3://n/x holds a GiB of GLACIER; q's
// "x", a GiB of GLACIER with no location, may stand for either GLACIER GiB.
// No move of "a" is booked, since the GLACIER at s3://n/x is no one's by its
// class, but p's run adopts the STANDARD GiB, which "a" may stand for, and
// counts all of. It closes "a" then, at the snapshot, from when that data
// is counted. Before, "a" stayed open, moved, beside it on every run, and
// p's GiB was counted twice for good.
func TestPlanReconcile_AMovedEntryClosesWhenItsDataIsAdopted(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	a.UploadID = "up-a"
	x := locatedEntry("x", "q", config.StorageClassGlacier, gib, gib, 1)
	x.UploadID, x.Location = "up-a", ""
	c := daysBefore(30)
	both := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	listings := append(movedFrom(movedUploadAt(both, c, c)),
		listingAt("s3://n/x", map[string]ListedUpload{"up-a": movedUploadAt(dataIn("GLACIER", gib, 1), c, c)}))
	out := AccrualLedger{Entries: []AccrualEntry{a, x}}
	for n := range 3 {
		at := reconcileAt.Add(time.Duration(n) * 24 * time.Hour)
		next, rep, err := planReconcile(out, ReconcileRequest{Project: "p", Adopt: true, At: at, Listings: listings}, testOpen, nil)
		require.NoError(t, err)
		if n == 0 {
			require.ElementsMatch(t, []ReconcileCode{ReconcileAdopted, ReconcileGone}, codesOf(rep))
			for _, ch := range rep.Changes {
				switch ch.Code {
				case ReconcileGone:
					assert.Equal(t, "a", ch.EntryID)
					assert.Contains(t, ch.Detail, `is adopted into project "p" in its place (adopted)`)
				case ReconcileAdopted:
					assert.Contains(t, ch.Detail, `adopted into project "p" in place of entry "a"`)
					assert.NotContains(t, ch.Detail, "counted twice", "a doesn't stay open beside it")
				}
			}
			assert.Nil(t, skipOf(rep, "a"), "a isn't reported moved")
			closedA := entryByID(t, next, "a")
			end, ok := closedA.ClosedAt()
			require.True(t, ok)
			assert.Equal(t, at, end, "a is closed at the snapshot, from when the data adopted is counted")
		} else {
			assert.Empty(t, rep.Changes, "run %d changes nothing", n+1)
		}
		out = next
	}
	assert.ElementsMatch(t, []string{"q:GLACIER", "p:STANDARD"}, openClasses(out), "p's STANDARD GiB is counted once")
}

// TestPlanReconcile_AMovedEntryTheDataAdoptedDoesntCoverStaysOpen (F3): as
// above, but "a" is 2 GiB, and the STANDARD adopted only one, so "a" may
// stand for more than that data: it stays open, moved, and the GiB adopted
// is counted twice, which errs high, for as long as s3://n/x, which "a" may
// have been moved to too, lists its upload.
func TestPlanReconcile_AMovedEntryTheDataAdoptedDoesntCoverStaysOpen(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, 2*gib, 2*gib, 2)
	a.UploadID = "up-a"
	x := locatedEntry("x", "q", config.StorageClassGlacier, gib, gib, 1)
	x.UploadID, x.Location = "up-a", ""
	c := daysBefore(30)
	both := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	listings := append(movedFrom(movedUploadAt(both, c, c)),
		listingAt("s3://n/x", map[string]ListedUpload{"up-a": movedUploadAt(dataIn("GLACIER", gib, 1), c, c)}))
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, x)
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
	assert.Contains(t, rep.Changes[0].Detail, "may be counted twice, which errs high")
	s := skipOf(rep, "a")
	require.NotNil(t, s)
	assert.Equal(t, ReconcileMoved, s.Code)

	_, rep, err := planReconcile(out, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt.Add(24 * time.Hour), Listings: listings}, testOpen, nil)
	require.NoError(t, err)
	assert.Empty(t, rep.Changes)
	require.NotNil(t, skipOf(rep, "a"), "a stays open while s3://n/x lists its upload")

	_, rep, err = planReconcile(out, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt.Add(24 * time.Hour), Listings: movedFrom(movedUploadAt(both, c, c))}, testOpen, nil)
	require.NoError(t, err)
	assert.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep), "once it doesn't, a closes as gone")
}

// TestPlanReconcile_AMoveNoRunCanBookNamesNoRun (F6): p's "pm" is 2 GiB of
// STANDARD recorded at movedTo, which now lists a GiB of STANDARD and 2 GiB
// of GLACIER, so a lifecycle rule may have moved pm's data into GLACIER; q's
// "q1", a GiB of GLACIER at testLocation, was moved there too. Whose the
// GLACIER is can't be told, so q's run with --adopt refuses q1's move. The
// runs without --adopt, of q and of every project, named that run as the
// way out; they give its refusal instead.
func TestPlanReconcile_AMoveNoRunCanBookNamesNoRun(t *testing.T) {
	up := daysBefore(200)
	pm := locatedEntry("pm", "p", config.StorageClassStandard, 2*gib, 2*gib, 2)
	pm.UploadID, pm.Location, pm.Start, pm.AccrueFrom = "up-a", movedTo, up, up
	q1 := locatedEntry("q1", "q", config.StorageClassGlacier, gib, gib, 1)
	q1.UploadID, q1.Start, q1.AccrueFrom = "up-a", up, up
	written := up.Add(-time.Minute)
	data := map[string]ListedClass{
		"STANDARD": {Bytes: gib, Objects: 1, Oldest: written, Newest: written},
		"GLACIER":  {Bytes: 2 * gib, Objects: 2, Oldest: written, Newest: daysBefore(30)},
	}
	listings := movedFrom(ListedUpload{Data: data, Manifest: true, Newest: daysBefore(30)})
	const refusal = `entries of "p", "q" may each stand for its data there in "GLACIER"`
	for _, run := range []ReconcileRequest{{Project: "q", Adopt: true}, {Project: "q"}, {}} {
		run.Listings = listings
		_, rep := planOf(t, run, pm, q1)
		s := skipOf(rep, "q1")
		require.NotNil(t, s, "project %q, adopt %v", run.Project, run.Adopt)
		assert.Equal(t, ReconcileMoved, s.Code)
		assert.Contains(t, s.Reason, refusal, "project %q, adopt %v", run.Project, run.Adopt)
		assert.NotContains(t, s.Reason, "--adopt", "project %q, adopt %v: no run books it", run.Project, run.Adopt)
	}
}

// TestPlanReconcile_ASecondGenerationReplicaIsAReplica (F5, R1): "a" was
// opened by reconcile from the copy it was moved to, so its Start is its
// data's LastModified, to the second. S3 Replication copied that to
// movedTo, keeping it. The copy is as old as the entry, so it is a replica,
// whether "a" is open or closed: nothing is booked.
func TestPlanReconcile_ASecondGenerationReplicaIsAReplica(t *testing.T) {
	c := daysBefore(100).Truncate(time.Second)
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	a.Start, a.AccrueFrom, a.Origin = c, c, AccrualReconciled
	listings := movedFrom(movedUploadAt(dataIn("STANDARD", gib, 1), c, c))

	_, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
	assert.Empty(t, rep.Changes)
	s := skipOf(rep, "a")
	require.NotNil(t, s)
	assert.Equal(t, ReconcileReplica, s.Code)
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, ReconcileReplica, rep.Untracked[0].Code)
	assert.Equal(t, movedTo, rep.Untracked[0].Location)

	_, rep = planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, goneAt(a, daysBefore(10)))
	assert.Empty(t, rep.Changes, "closed, its copy isn't adopted either")
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, ReconcileReplica, rep.Untracked[0].Code)
}

// TestPlanReconcile_ARawPricedEntryWithFewerObjectsMayBeInAnotherClass (F5,
// R14): p's "pm", raw-priced (its stored size unmeasured), counts two
// objects of STANDARD at movedTo, which lists one, beside a GiB of GLACIER
// that q's moved "q1" may stand for. A listing can't compare a raw-priced
// entry's bytes, but its objects tell that some of its data may be in
// GLACIER now: it is held open (mixed_projects), not corrected.
func TestPlanReconcile_ARawPricedEntryWithFewerObjectsMayBeInAnotherClass(t *testing.T) {
	pm := locatedEntry("pm", "p", config.StorageClassStandard, 2*gib, 0, 2)
	pm.UploadID, pm.Location = "up-a", movedTo
	q1 := locatedEntry("q1", "q", config.StorageClassGlacier, gib, gib, 1)
	q1.UploadID = "up-a"
	data := map[string]ListedClass{"STANDARD": {Bytes: 2 * gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	listings := []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{}),
		listingAt(movedTo, map[string]ListedUpload{"up-a": storedUpload(data)}),
	}
	_, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, pm, q1)
	for _, c := range rep.Changes {
		assert.NotEqual(t, "pm", c.EntryID, "pm isn't corrected: %s", c.Code)
	}
	s := skipOf(rep, "pm")
	require.NotNil(t, s)
	assert.Equal(t, ReconcileMixedProjects, s.Code)
}

// TestPlanReconcile_AReplicaOfTwoProjectsIsAttributedByClass (F4): p's "a"
// (GLACIER_IR) and q's "q1" (GLACIER), both at testLocation, were
// replicated to movedTo and closed as gone, a 10 days before the snapshot
// and q1 12. Each class there goes to the project whose closed entry was in
// it: p's run reports the GLACIER_IR as p's, to date, and the GLACIER as
// q's. Each project dates its own with --moved-at, no earlier than its own
// entry's close. Before, every --moved-at was refused, and the data was
// counted by no one for good.
func TestPlanReconcile_AReplicaOfTwoProjectsIsAttributedByClass(t *testing.T) {
	written := daysBefore(40).Add(-time.Minute)
	a, _ := replicatedA()
	a = goneAt(a, daysBefore(10))
	q1 := locatedEntry("q1", "q", config.StorageClassGlacier, gib, gib, 1)
	q1.UploadID, q1.Start, q1.AccrueFrom = "up-a", daysBefore(40), daysBefore(40)
	q1 = goneAt(q1, daysBefore(12))
	data := map[string]ListedClass{"GLACIER_IR": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	listings := movedFrom(movedUploadAt(data, written, written))
	l := AccrualLedger{Entries: []AccrualEntry{a, q1}}

	for _, run := range []ReconcileRequest{{Project: "p", Adopt: true}, {Project: "q", Adopt: true}, {Project: "p"}, {}} {
		run.At, run.Listings = reconcileAt, listings
		_, rep, err := planReconcile(l, run, testOpen, nil)
		require.NoError(t, err)
		assert.Empty(t, rep.Changes, "project %q, adopt %v", run.Project, run.Adopt)
		require.Len(t, rep.Untracked, 2, "project %q, adopt %v", run.Project, run.Adopt)
		ir, g := untrackedIn(rep, "GLACIER_IR"), untrackedIn(rep, "GLACIER")
		require.NotNil(t, ir)
		require.NotNil(t, g)
		assert.Equal(t, ReconcileReplica, ir.Code)
		assert.Equal(t, ReconcileReplica, g.Code)
		assert.Contains(t, ir.Reason, `budget reconcile "p" --adopt --moved-at up-a=TIME`)
		assert.Contains(t, ir.Reason, "at or after "+daysBefore(10).Format(time.RFC3339))
		assert.Contains(t, g.Reason, `budget reconcile "q" --adopt --moved-at up-a=TIME`)
		assert.Contains(t, g.Reason, "at or after "+daysBefore(12).Format(time.RFC3339))
	}

	moved := func(l AccrualLedger, project string, at time.Time) (AccrualLedger, ReconcileReport, error) {
		return planReconcile(l, ReconcileRequest{Project: project, Adopt: true, At: reconcileAt, Listings: listings,
			MovedAt: map[string]time.Time{"up-a": at}}, testOpen, nil)
	}
	_, _, err := moved(l, "p", daysBefore(11))
	require.ErrorIs(t, err, ErrMovedAt, "before a's close")
	pBooked, rep, err := moved(l, "p", daysBefore(5))
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, "p", rep.Changes[0].Project)
	assert.Equal(t, config.StorageClassGlacierIR, rep.Changes[0].Class)
	assert.Equal(t, daysBefore(5), rep.Changes[0].At)
	require.NotNil(t, untrackedIn(rep, "GLACIER"), "q's share isn't booked to p")

	_, _, err = moved(pBooked, "q", daysBefore(13))
	require.ErrorIs(t, err, ErrMovedAt, "before q1's close")
	both, rep, err := moved(pBooked, "q", daysBefore(11))
	require.NoError(t, err, "q's TIME may be before a's close")
	require.Equal(t, []ReconcileCode{ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, "q", rep.Changes[0].Project)
	assert.Equal(t, config.StorageClassGlacier, rep.Changes[0].Class)
	assert.Empty(t, rep.Untracked)
	assert.ElementsMatch(t, []string{"p:GLACIER_IR", "q:GLACIER"}, openClasses(both))

	for _, project := range []string{"p", "q"} {
		_, rep, err = planReconcile(both, ReconcileRequest{Project: project, Adopt: true, At: reconcileAt.Add(24 * time.Hour), Listings: listings}, testOpen, nil)
		require.NoError(t, err)
		assert.Empty(t, rep.Changes, "booked once: %s", project)
		assert.Empty(t, rep.Untracked, "booked once: %s", project)
	}
}

// TestPlanReconcile_AReplicaWhoseOwnerCantBeToldIsReportedUncounted (F4):
// p's "a" and q's "q2", both GLACIER_IR at testLocation, were replicated to
// movedTo and closed as gone. Whose the GLACIER_IR there is can't be told,
// so no run books it, and no --moved-at is taken. Every run reports it,
// with its rate there and a month of it at that rate, as counted by no
// project's budget, which errs low, and which the budget gate doesn't see.
func TestPlanReconcile_AReplicaWhoseOwnerCantBeToldIsReportedUncounted(t *testing.T) {
	written := daysBefore(40).Add(-time.Minute)
	a, _ := replicatedA()
	a = goneAt(a, daysBefore(10))
	q2 := locatedEntry("q2", "q", config.StorageClassGlacierIR, gib, gib, 1)
	q2.UploadID, q2.Start, q2.AccrueFrom = "up-a", daysBefore(40), daysBefore(40)
	q2 = goneAt(q2, daysBefore(10))
	data := dataIn("GLACIER_IR", 2*gib, 2)
	listings := movedFrom(movedUploadAt(data, written, written))
	l := AccrualLedger{Entries: []AccrualEntry{a, q2}}

	priced := AccrualEntry{Class: config.StorageClassGlacierIR, Region: movedRegion, StoredBytes: 2 * gib, Objects: 2}
	testOpen(&priced)
	want := priced.monthly(2*gib, 2)
	require.Positive(t, want.NetCost)

	for _, run := range []ReconcileRequest{{Project: "p", Adopt: true}, {Project: "q", Adopt: true}, {Project: "p"}, {}} {
		run.At, run.Listings = reconcileAt, listings
		_, rep, err := planReconcile(l, run, testOpen, nil)
		require.NoError(t, err)
		assert.Empty(t, rep.Changes, "project %q, adopt %v", run.Project, run.Adopt)
		require.Len(t, rep.Untracked, 1, "project %q, adopt %v", run.Project, run.Adopt)
		u := rep.Untracked[0]
		assert.Equal(t, ReconcileReplica, u.Code)
		assert.Equal(t, dataIn("GLACIER_IR", 2*gib, 2), undated(u.Data))
		require.NotNil(t, u.Rate, "the rate there is reported")
		assert.InDelta(t, priced.Rate.Net, u.Rate.Net, 1e-12)
		require.NotNil(t, u.Uncounted, "a month of it at that rate is reported")
		assert.InDelta(t, want.NetCost, u.Uncounted.NetCost, 1e-9)
		assert.Contains(t, u.Reason, `the upload's entries are in projects "p", "q", and entries of "p", "q" were in "GLACIER_IR"`)
		assert.Contains(t, u.Reason, "no project's budget counts it, which errs low, and the budget gate doesn't see it")
		assert.NotContains(t, u.Reason, "--moved-at")
	}
	for _, project := range []string{"p", "q"} {
		_, _, err := planReconcile(l, ReconcileRequest{Project: project, Adopt: true, At: reconcileAt, Listings: listings,
			MovedAt: map[string]time.Time{"up-a": daysBefore(5)}}, testOpen, nil)
		require.ErrorIs(t, err, ErrMovedAt, project)
	}
}

// TestPlanReconcile_AReplicaInAnOpenEntrysClassOfAnotherProject (F4): p's
// "a", GLACIER_IR at testLocation, was replicated to movedTo and closed as
// gone; q's "q3", GLACIER_IR at s3://n/x, is open there, its data stored.
// The GLACIER_IR at movedTo may be a copy of either, so whose it is can't be
// told: it is reported counted by no project, and p's --moved-at is
// refused. Only p's closed entry was in that class, but q's open one is too.
func TestPlanReconcile_AReplicaInAnOpenEntrysClassOfAnotherProject(t *testing.T) {
	const n = "s3://n/x"
	written := daysBefore(40).Add(-time.Minute)
	a, _ := replicatedA()
	a = goneAt(a, daysBefore(10))
	q3 := locatedEntry("q3", "q", config.StorageClassGlacierIR, gib, gib, 1)
	q3.UploadID, q3.Location = "up-a", n
	listings := append(movedFrom(movedUploadAt(dataIn("GLACIER_IR", gib, 1), written, written)),
		listingAt(n, map[string]ListedUpload{"up-a": storedUpload(dataIn("GLACIER_IR", gib, 1))}))
	l := AccrualLedger{Entries: []AccrualEntry{a, q3}}
	_, rep, err := planReconcile(l, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt, Listings: listings}, testOpen, nil)
	require.NoError(t, err)
	assert.Empty(t, rep.Changes)
	u := untrackedIn(rep, "GLACIER_IR")
	require.NotNil(t, u)
	assert.Equal(t, movedTo, u.Location)
	assert.NotNil(t, u.Uncounted, "counted by no project")
	assert.Contains(t, u.Reason, `entries of "p", "q" were in "GLACIER_IR"`)

	_, _, err = planReconcile(l, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt, Listings: listings,
		MovedAt: map[string]time.Time{"up-a": daysBefore(5)}}, testOpen, nil)
	require.ErrorIs(t, err, ErrMovedAt)
}

// TestPlanReconcile_AMoveRefusedForAnUnlistedLocationDoesntWait (G8
// decision): "a" was moved to movedTo and to s3://n/x, both listed and
// adoptable, but p's "b", of the same upload, is open under s3://o/x, which
// the run doesn't list, and may stand for that data. A run that lists
// s3://o/x checks there, so the move isn't one that waits for data it can't
// read yet (moveWait): without --adopt, "a" is reported as a move that
// can't be booked, and the data at neither location as waiting for the
// other's.
func TestPlanReconcile_AMoveRefusedForAnUnlistedLocationDoesntWait(t *testing.T) {
	const n, o = "s3://n/x", "s3://o/x"
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	b := locatedEntry("b", "p", config.StorageClassStandard, gib, gib, 1)
	b.UploadID, b.Location = "up-a", o
	copied := daysBefore(30)
	listings := append(movedFrom(movedUploadAt(dataIn("GLACIER_IR", gib, 1), copied, copied)),
		listingAt(n, map[string]ListedUpload{"up-a": movedUploadAt(dataIn("GLACIER_IR", gib, 1), copied, copied)}))
	for _, adopt := range []bool{true, false} {
		out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: adopt, Listings: listings}, a, b)
		assert.Empty(t, rep.Changes, "adopt %v", adopt)
		assert.Empty(t, entryByID(t, out, "a").Closes, "adopt %v", adopt)
		require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep), "adopt %v", adopt)
		assert.Contains(t, rep.Skipped[0].Reason, `its upload has an open entry under "`+o+`", which this run doesn't list`, "adopt %v", adopt)
		if !adopt {
			assert.Contains(t, rep.Skipped[0].Reason, "its move can't be booked: ", "it doesn't wait")
		}
		require.Len(t, rep.Untracked, 2, "adopt %v", adopt)
		for _, u := range rep.Untracked {
			assert.NotEqual(t, ReconcileMoved, u.Code, "adopt %v: %s", adopt, u.Location)
			assert.NotContains(t, u.Reason, "waits for", "adopt %v: %s", adopt, u.Location)
		}
	}
}
