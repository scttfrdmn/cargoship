package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1979 review, round 4 (a5af's review of af4d9b41). A class of a copy where
// only an open entry elsewhere was, and no closed one, is another copy of
// that entry's data, not a copy made by S3 Replication of closed entries
// (F8). A class is a project's only where its data counts no more than that
// project's entries in it (F7). --moved-at is no earlier than the latest
// Start of the owning project's entries (F8's defence), not their written(),
// which a correction dates at the snapshot that found the data.

// TestPlanReconcile_AClassOnlyAnOpenEntryIsInIsAnotherCopy (F8): p's "ep",
// STANDARD at testLocation, was replicated to movedTo and closed as gone;
// q's "q3", GLACIER, is open at s3://n/x, its data stored there. movedTo
// lists a GiB of each, as old as ep's data. The GLACIER there isn't a copy of
// closed entries, none of which was in GLACIER: it is another copy of q3's,
// which q's run adopts from the snapshot, as before round 3's point 3. q's
// --moved-at, which booked it from any time at all (37 years of GLACIER from
// 1990), is refused.
func TestPlanReconcile_AClassOnlyAnOpenEntryIsInIsAnotherCopy(t *testing.T) {
	const n = "s3://n/x"
	written := daysBefore(40).Add(-time.Minute)
	ep := locatedEntry("ep", "p", config.StorageClassStandard, gib, gib, 1)
	ep.UploadID, ep.Start, ep.AccrueFrom = "up-a", daysBefore(40), daysBefore(40)
	ep = goneAt(ep, daysBefore(10))
	q3 := locatedEntry("q3", "q", config.StorageClassGlacier, gib, gib, 1)
	q3.UploadID, q3.Location = "up-a", n
	both := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	listings := append(movedFrom(movedUploadAt(both, written, written)),
		listingAt(n, map[string]ListedUpload{"up-a": storedUpload(dataIn("GLACIER", gib, 1))}))
	l := AccrualLedger{Entries: []AccrualEntry{ep, q3}}

	_, rep, err := planReconcile(l, ReconcileRequest{Project: "q", Adopt: true, At: reconcileAt, Listings: listings}, testOpen, nil)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep), "q's run adopts the GLACIER copy")
	assert.Equal(t, "q", rep.Changes[0].Project)
	assert.Equal(t, movedTo, rep.Changes[0].Location)
	assert.Equal(t, config.StorageClassGlacier, rep.Changes[0].Class)
	s := untrackedIn(rep, "STANDARD")
	require.NotNil(t, s)
	assert.Equal(t, ReconcileReplica, s.Code, "the STANDARD is still a copy of p's closed entry")

	for _, at := range []time.Time{time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC), daysBefore(5)} {
		_, _, err = planReconcile(l, ReconcileRequest{Project: "q", Adopt: true, At: reconcileAt, Listings: listings,
			MovedAt: map[string]time.Time{"up-a": at}}, testOpen, nil)
		require.ErrorIs(t, err, ErrMovedAt, "q's --moved-at %s", at)
	}

	_, rep, err = planReconcile(l, ReconcileRequest{Project: "p", At: reconcileAt, Listings: listings}, testOpen, nil)
	require.NoError(t, err)
	g := untrackedIn(rep, "GLACIER")
	require.NotNil(t, g)
	assert.NotEqual(t, ReconcileReplica, g.Code, "the GLACIER isn't a copy of closed entries")
	assert.Contains(t, g.Reason, `budget reconcile "q" --adopt`)
}

// TestPlanReconcile_AReplicaLargerThanItsOwnersEntriesIsUncounted (F7): p's
// "ep" (STANDARD) and q's "eq" (GLACIER), a GiB each, were replicated to
// movedTo, where a replication rule's destination class put both copies in
// STANDARD, and closed as gone. Only p's closed entry was in STANDARD, but
// the 2 GiB there are more than it stood for, so part of it may be q's:
// whose it is can't be told. It is reported, every run, as counted by no
// project, and neither project's --moved-at books it. Before, all of it was
// p's, so p's budget was charged q's GiB.
func TestPlanReconcile_AReplicaLargerThanItsOwnersEntriesIsUncounted(t *testing.T) {
	written := daysBefore(40).Add(-time.Minute)
	ep := locatedEntry("ep", "p", config.StorageClassStandard, gib, gib, 1)
	eq := locatedEntry("eq", "q", config.StorageClassGlacier, gib, gib, 1)
	var l AccrualLedger
	for _, e := range []AccrualEntry{ep, eq} {
		e.UploadID, e.Start, e.AccrueFrom = "up-a", daysBefore(40), daysBefore(40)
		l.Entries = append(l.Entries, goneAt(e, daysBefore(10)))
	}
	for name, data := range map[string]ListedClass{
		"more bytes and objects": {Bytes: 2 * gib, Objects: 2},
		"more bytes":             {Bytes: 2 * gib, Objects: 1},
		"more objects":           {Bytes: gib, Objects: 2},
	} {
		t.Run(name, func(t *testing.T) {
			listings := movedFrom(movedUploadAt(map[string]ListedClass{"STANDARD": data}, written, written))
			for _, run := range []ReconcileRequest{{Project: "p", Adopt: true}, {Project: "q", Adopt: true}, {}} {
				run.At, run.Listings = reconcileAt, listings
				_, rep, err := planReconcile(l, run, testOpen, nil)
				require.NoError(t, err)
				assert.Empty(t, rep.Changes, "project %q", run.Project)
				u := untrackedIn(rep, "STANDARD")
				require.NotNil(t, u, "project %q", run.Project)
				assert.Equal(t, ReconcileReplica, u.Code, "project %q", run.Project)
				assert.NotNil(t, u.Uncounted, "project %q: counted by no project", run.Project)
				assert.NotNil(t, u.Rate, "project %q", run.Project)
				assert.Contains(t, u.Reason, `more than entries of "p" in "STANDARD" stood for`, "project %q", run.Project)
			}
			for _, project := range []string{"p", "q"} {
				_, _, err := planReconcile(l, ReconcileRequest{Project: project, Adopt: true, At: reconcileAt, Listings: listings,
					MovedAt: map[string]time.Time{"up-a": daysBefore(5)}}, testOpen, nil)
				require.ErrorIs(t, err, ErrMovedAt, "%s's --moved-at", project)
			}
		})
	}
}

// TestPlanReconcile_AReplicaOfOneProjectInAnotherClassIsItsOwn (pins M-b):
// p's "ep", STANDARD, was replicated into DEEP_ARCHIVE at movedTo and closed
// as gone. None of the upload's entries was in DEEP_ARCHIVE, but all of them
// are p's, so the copy is p's whatever its class, and p's --moved-at books it.
func TestPlanReconcile_AReplicaOfOneProjectInAnotherClassIsItsOwn(t *testing.T) {
	written := daysBefore(40).Add(-time.Minute)
	ep := locatedEntry("ep", "p", config.StorageClassStandard, gib, gib, 1)
	ep.UploadID, ep.Start, ep.AccrueFrom = "up-a", daysBefore(40), daysBefore(40)
	ep = goneAt(ep, daysBefore(10))
	listings := movedFrom(movedUploadAt(dataIn("DEEP_ARCHIVE", gib, 1), written, written))
	l := AccrualLedger{Entries: []AccrualEntry{ep}}

	_, rep, err := planReconcile(l, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt, Listings: listings}, testOpen, nil)
	require.NoError(t, err)
	assert.Empty(t, rep.Changes)
	u := untrackedIn(rep, "DEEP_ARCHIVE")
	require.NotNil(t, u)
	assert.Equal(t, ReconcileReplica, u.Code)
	assert.Nil(t, u.Uncounted, "it is p's")
	assert.Contains(t, u.Reason, `budget reconcile "p" --adopt --moved-at up-a=TIME`)

	_, rep, err = planReconcile(l, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt, Listings: listings,
		MovedAt: map[string]time.Time{"up-a": daysBefore(5)}}, testOpen, nil)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, config.StorageClassDeepArchive, rep.Changes[0].Class)
	assert.Equal(t, daysBefore(5), rep.Changes[0].At)
}

// TestPlanReconcile_MovedAtIsNoEarlierThanTheEntriesStart (F8's defence):
// --moved-at's lower bound is the latest Start of the owning project's
// entries, so no project is booked before its entry existed. Not their
// written(): "a", recorded 60 days before the snapshot, grew to 2 GiB 52
// days before, which a correction found 50 days before, and the copy was
// made 51 days before. That TIME is before the correction, and is accepted.
func TestPlanReconcile_MovedAtIsNoEarlierThanTheEntriesStart(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	a.Start, a.AccrueFrom = daysBefore(60), daysBefore(60)
	a.Closes = []AccrualClose{{ID: "grew", At: daysBefore(50), RemainingBytes: 2 * gib, RemainingObjects: 2, Reason: CloseReconcile}}
	listings := replicaOf(dataIn("GLACIER_IR", 2*gib, 2), daysBefore(52), daysBefore(52))
	moved := func(at time.Time) (AccrualLedger, ReconcileReport, error) {
		return planReconcile(AccrualLedger{Entries: []AccrualEntry{a}}, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt,
			Listings: listings, MovedAt: map[string]time.Time{"up-a": at}}, testOpen, nil)
	}
	_, rep, err := moved(daysBefore(51))
	require.NoError(t, err, "a TIME before the correction that found the data copied")
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, daysBefore(51), rep.Changes[1].At)
	_, _, err = moved(daysBefore(61))
	require.ErrorIs(t, err, ErrMovedAt, "before the entry existed")
}

// TestPlanReconcile_MovedAtNeedsAClosedEntryToBoundIt (F8's defence): a copy
// of closed entries attributed to a project none of whose entries there is
// closed would have no lower bound on --moved-at (closedBy). No class is
// attributed so now (F8), but if one were, its --moved-at is refused.
func TestPlanReconcile_MovedAtNeedsAClosedEntryToBoundIt(t *testing.T) {
	p := &reconcilePlan{
		req: ReconcileRequest{Project: "q", Adopt: true},
		at:  reconcileAt,
		closedReps: map[[2]string]*closedReplica{{movedTo, "up-a"}: {
			classes: map[string]bool{"GLACIER": true}, from: []string{testLocation}, projects: []string{"p"},
			owners: map[string]string{"GLACIER": "q"}, closedBy: map[string]time.Time{"p": daysBefore(10)},
			startBy: map[string]time.Time{},
		}},
	}
	for _, at := range []time.Time{time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC), daysBefore(5)} {
		err := p.datesClosedReplica("up-a", at)
		require.ErrorIs(t, err, ErrMovedAt, "%s", at)
		assert.Contains(t, err.Error(), `none of project "q"'s entries there is closed`)
	}
}

// TestPlanReconcile_AMovedEntryOfMoreBytesStaysOpen (pins M-e): p's "a" is 2
// GiB in one object, moved; the STANDARD adopted in its place is a GiB in
// one object. The objects match, but the measured bytes don't, so "a" may
// stand for more than that data, and stays open, moved, beside it.
func TestPlanReconcile_AMovedEntryOfMoreBytesStaysOpen(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, 2*gib, 2*gib, 1)
	a.UploadID = "up-a"
	x := locatedEntry("x", "q", config.StorageClassGlacier, gib, gib, 1)
	x.UploadID, x.Location = "up-a", ""
	c := daysBefore(30)
	both := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	listings := append(movedFrom(movedUploadAt(both, c, c)),
		listingAt("s3://n/x", map[string]ListedUpload{"up-a": movedUploadAt(dataIn("GLACIER", gib, 1), c, c)}))
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, x)
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
	assert.Empty(t, entryByID(t, out, "a").Closes, "a isn't closed against less than it counts")
	s := skipOf(rep, "a")
	require.NotNil(t, s)
	assert.Equal(t, ReconcileMoved, s.Code)
}
