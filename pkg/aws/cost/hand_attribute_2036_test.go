package cost

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2036: `budget reconcile --attribute UPLOAD:CLASS=TIME`, the hand
// counterpart of --moved-at for data no run can attribute (#1979 review,
// round 4, F4), and the first sightings that bound its TIME.

// uncountedAt is the F4 copy, its snapshot snap: p's "a" and q's "q2", each
// a GiB of GLACIER_IR of "up-a" at testLocation, recorded 40 days before snap
// and closed as gone 10 days before it, and "up-a" at movedTo, 2 GiB of
// GLACIER_IR last modified before they were recorded: a copy made by S3
// Replication of what either stood for, whose it is can't be told.
func uncountedAt(snap time.Time) ([]AccrualEntry, []ReconcileListing) {
	before := func(n int) time.Time { return snap.AddDate(0, 0, -n) }
	entry := func(id, project string) AccrualEntry {
		e := locatedEntry(id, project, config.StorageClassGlacierIR, gib, gib, 1)
		e.UploadID, e.Start, e.AccrueFrom = "up-a", before(40), before(40)
		return goneAt(e, before(10))
	}
	written := before(40).Add(-time.Minute)
	return []AccrualEntry{entry("a", "p"), entry("q2", "q")}, movedFrom(movedUploadAt(dataIn("GLACIER_IR", 2*gib, 2), written, written))
}

// planLedger plans req (at reconcileAt when it names no time, with the
// default minimum age) against l.
func planLedger(t *testing.T, l AccrualLedger, req ReconcileRequest) (AccrualLedger, ReconcileReport) {
	t.Helper()
	if req.At.IsZero() {
		req.At = reconcileAt
	}
	req.MinAge = DefaultReconcileMinAge
	out, rep, err := planReconcile(l, req, testOpen, nil)
	require.NoError(t, err)
	return out, rep
}

// attributeReq is p's run with --adopt that attributes up-a's GLACIER_IR
// at at, listing listings.
func attributeReq(listings []ReconcileListing, at time.Time) ReconcileRequest {
	return ReconcileRequest{Project: "p", Adopt: true, Listings: listings, MinAge: DefaultReconcileMinAge,
		Attribute: []ReconcileAttribute{{UploadID: "up-a", Class: "GLACIER_IR", At: at}}, Note: "p's copy, by its tags"}
}

// TestPlanReconcile_RecordsAFirstSighting: a run that reports data counted
// by no project's budget records the snapshot that first listed it so, by
// upload, location and class, and names it, as the bound of --attribute's
// TIME; a later run keeps the first. A run that lists the location without
// the data removes it; one that doesn't list it, or finds its bucket
// missing, keeps it.
func TestPlanReconcile_RecordsAFirstSighting(t *testing.T) {
	entries, listings := uncountedAt(reconcileAt)
	want := AccrualSighting{UploadID: "up-a", Location: movedTo, Class: "GLACIER_IR", At: reconcileAt}
	for _, run := range []ReconcileRequest{{Project: "p", Adopt: true}, {Project: "p"}, {}} {
		run.Listings = listings
		out, rep := planLedger(t, AccrualLedger{Entries: entries}, run)
		require.Len(t, rep.Untracked, 1)
		u := rep.Untracked[0]
		require.NotNil(t, u.Uncounted, "counted by no project's budget")
		assert.Equal(t, reconcileAt, u.FirstListed, "first listed so at this snapshot")
		assert.Contains(t, u.Reason, "it was first listed here so at 2027-03-01T12:00:00Z")
		assert.Contains(t, u.Reason, `--adopt --attribute up-a:GLACIER_IR=TIME --note TEXT, TIME being when the copy here was made, `+
			`between 2027-02-19T12:00:00Z and 2027-03-01T12:00:00Z`)
		assert.Equal(t, []AccrualSighting{want}, out.Sightings)
		assert.Equal(t, 1, rep.SightingsRecorded)
		assert.Empty(t, rep.Changes)
	}

	out, _ := planLedger(t, AccrualLedger{Entries: entries}, ReconcileRequest{Listings: listings})
	later, rep := planLedger(t, out, ReconcileRequest{At: reconcileAt.Add(24 * time.Hour), Listings: listings})
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, reconcileAt, rep.Untracked[0].FirstListed, "the first sighting is kept")
	assert.Equal(t, out.Sightings, later.Sightings)
	assert.Zero(t, rep.SightingsRecorded)
	assert.Zero(t, rep.SightingsRemoved)

	empty := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{}),
		{Location: movedTo, Region: movedRegion, Uploads: map[string]ListedUpload{}}}
	gone, rep := planLedger(t, out, ReconcileRequest{At: reconcileAt.Add(24 * time.Hour), Listings: empty})
	assert.Empty(t, gone.Sightings, "no longer listed there: removed")
	assert.Equal(t, 1, rep.SightingsRemoved)

	missing := slices.Clone(empty)
	missing[1].BucketMissing = true
	for name, req := range map[string]ReconcileRequest{
		"not listed":         {Project: "p", Listings: empty[:1], Unlisted: []string{movedTo}},
		"its bucket missing": {Listings: missing},
	} {
		kept, rep := planLedger(t, out, req)
		assert.Equal(t, out.Sightings, kept.Sightings, name)
		assert.Zero(t, rep.SightingsRemoved, name)
	}
}

// TestPlanReconcile_AttributeOpensUncountedData: --attribute up-a:
// GLACIER_IR=TIME opens the copy no run can attribute in the run's project,
// from TIME, by hand (origin hand, op attribute, the snapshot it was made
// at and its note), as a change of code attributed, and removes its first
// sighting. TIME may be from the latest close, or Start, of the entries it
// may be a copy of, to the first sighting. A later run, of any project,
// books nothing again, and reports nothing uncounted.
func TestPlanReconcile_AttributeOpensUncountedData(t *testing.T) {
	entries, listings := uncountedAt(reconcileAt)
	seen, _ := planLedger(t, AccrualLedger{Entries: entries}, ReconcileRequest{Project: "q", Listings: listings})
	require.Len(t, seen.Sightings, 1)
	snap := reconcileAt.Add(24 * time.Hour)
	for name, from := range map[string]time.Time{
		"between":               daysBefore(5),
		"at the latest close":   daysBefore(10),
		"at the first sighting": reconcileAt,
	} {
		t.Run(name, func(t *testing.T) {
			req := attributeReq(listings, from)
			req.At = snap
			out, rep := planLedger(t, seen, req)
			require.Equal(t, []ReconcileCode{ReconcileAttributed}, codesOf(rep))
			c := rep.Changes[0]
			assert.Equal(t, "p", c.Project)
			assert.Equal(t, movedTo, c.Location)
			assert.Equal(t, config.StorageClassGlacierIR, c.Class)
			assert.Equal(t, from, c.At, "dated TIME")
			assert.Equal(t, 2*gib, c.ToBytes)
			assert.Contains(t, c.Detail, "attributed by hand to project \"p\"")
			e := entryByID(t, out, c.EntryID)
			assert.Equal(t, AccrualByHand, e.Origin)
			assert.Equal(t, AccrualHand{Op: HandAttribute, At: snap, Note: "p's copy, by its tags"}, e.Hand)
			assert.Equal(t, from, e.Start)
			assert.Equal(t, from, e.AccrueFrom)
			assert.Equal(t, 2*gib, e.StoredBytes)
			assert.Zero(t, e.RawBytes)
			assert.Empty(t, rep.Untracked)
			assert.Empty(t, out.Sightings, "attributed: its first sighting is removed")
			assert.Equal(t, 1, rep.SightingsRemoved)
			assert.Positive(t, out.ProjectCost("p", from, snap).Total().NetCost, "p counts it from TIME")

			for _, run := range []ReconcileRequest{{Project: "p", Adopt: true}, {Project: "q", Adopt: true}, {}} {
				run.At, run.Listings = snap.Add(24*time.Hour), listings
				again, rep := planLedger(t, out, run)
				assert.Empty(t, rep.Changes, "%+v: nothing is booked again", run)
				assert.Empty(t, rep.Untracked, "%+v: nothing is uncounted", run)
				assert.Empty(t, again.Sightings)
			}
		})
	}
}

// TestPlanReconcile_AttributeRefusals: an --attribute the run can't use is
// refused, as ErrAttribute, saying why: without --adopt, or a note, or with
// a note and no --attribute; given twice, or naming no class; with
// --moved-at for its upload; a TIME before the latest close or Start of
// the entries it may be a copy of, after the snapshot, or after the first
// sighting; for data the run doesn't report counted by no project's budget,
// naming --moved-at where the data is a project's by its class; and for
// data that isn't adoptable.
func TestPlanReconcile_AttributeRefusals(t *testing.T) {
	entries, listings := uncountedAt(reconcileAt)
	q1 := locatedEntry("q1", "q", config.StorageClassGlacier, gib, gib, 1)
	q1.UploadID, q1.Start, q1.AccrueFrom = "up-a", daysBefore(40), daysBefore(40)
	q1 = goneAt(q1, daysBefore(10))
	written := daysBefore(40).Add(-time.Minute)
	unmanifested := movedUploadAt(dataIn("GLACIER_IR", 2*gib, 2), written, written)
	unmanifested.Manifest = false
	sighted := AccrualLedger{Entries: entries, Sightings: []AccrualSighting{{UploadID: "up-a", Location: movedTo, Class: "GLACIER_IR", At: daysBefore(2)}}}
	with := func(f func(*ReconcileRequest)) ReconcileRequest {
		r := attributeReq(listings, daysBefore(5))
		f(&r)
		return r
	}
	for name, tc := range map[string]struct {
		l    AccrualLedger
		req  ReconcileRequest
		want string
	}{
		"without --adopt": {AccrualLedger{Entries: entries}, with(func(r *ReconcileRequest) { r.Adopt = false }),
			"attributes data to the run's project, which a run with --adopt does; give --adopt"},
		"without a note": {AccrualLedger{Entries: entries}, with(func(r *ReconcileRequest) { r.Note = "" }), "--note: its note is empty"},
		"a note alone": {AccrualLedger{Entries: entries}, with(func(r *ReconcileRequest) { r.Attribute = nil }),
			"--note says why --attribute is given, and this run is given none"},
		"twice": {AccrualLedger{Entries: entries}, with(func(r *ReconcileRequest) { r.Attribute = append(r.Attribute, r.Attribute[0]) }),
			"up-a:GLACIER_IR is given twice"},
		"no class": {AccrualLedger{Entries: entries}, with(func(r *ReconcileRequest) { r.Attribute[0].Class = "" }), "names no upload, no class, or no time"},
		"with --moved-at": {AccrualLedger{Entries: entries}, with(func(r *ReconcileRequest) { r.MovedAt = map[string]time.Time{"up-a": daysBefore(5)} }),
			"--moved-at up-a=2027-02-24T12:00:00Z is given for the same upload"},
		"before the latest close": {AccrualLedger{Entries: entries}, with(func(r *ReconcileRequest) { r.Attribute[0].At = daysBefore(11) }),
			`up-a:GLACIER_IR=2027-02-18T12:00:00Z: it isn't between 2027-02-19T12:00:00Z, the latest close, or record, of the entries under "s3://b/p" it may be ` +
				`a copy of, to which their storage is booked, and 2027-03-01T12:00:00Z, the snapshot`},
		"after the snapshot": {AccrualLedger{Entries: entries}, with(func(r *ReconcileRequest) { r.Attribute[0].At = reconcileAt.Add(time.Second) }),
			"and 2027-03-01T12:00:00Z, the snapshot"},
		"after the first sighting": {sighted, with(func(r *ReconcileRequest) { r.Attribute[0].At = daysBefore(1) }),
			"and 2027-02-27T12:00:00Z, when an --apply run first listed it here counted by no project's budget"},
		"no such upload": {AccrualLedger{Entries: entries}, with(func(r *ReconcileRequest) { r.Attribute[0].UploadID = "up-b" }),
			`this run finds no data of upload "up-b" in "GLACIER_IR" counted by no project's budget`},
		"another class": {AccrualLedger{Entries: entries}, with(func(r *ReconcileRequest) { r.Attribute[0].Class = "STANDARD" }),
			`this run finds no data of upload "up-a" in "STANDARD" counted by no project's budget`},
		"a project's by its class": {AccrualLedger{Entries: []AccrualEntry{q1}},
			with(func(r *ReconcileRequest) {
				r.Listings = movedFrom(movedUploadAt(dataIn("GLACIER", gib, 1), written, written))
				r.Attribute[0].Class = "GLACIER"
			}),
			`its data under "s3://m/x" in "GLACIER" is project "q"'s by its class: budget reconcile "q" --adopt --moved-at up-a=TIME books it`},
		"no final manifest": {AccrualLedger{Entries: entries}, with(func(r *ReconcileRequest) { r.Listings = movedFrom(unmanifested) }),
			"isn't adopted: it has no final manifest"},
	} {
		t.Run(name, func(t *testing.T) {
			req := tc.req
			req.At = reconcileAt
			_, _, err := planReconcile(tc.l, req, testOpen, nil)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrAttribute), "a usage error: %v", err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestPlanReconcile_MovedAtOnUncountedDataNamesAttribute: --moved-at for
// data whose it is can't be told is refused, as before, naming --attribute.
func TestPlanReconcile_MovedAtOnUncountedDataNamesAttribute(t *testing.T) {
	entries, listings := uncountedAt(reconcileAt)
	_, _, err := planReconcile(AccrualLedger{Entries: entries}, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt, Listings: listings,
		MovedAt: map[string]time.Time{"up-a": daysBefore(5)}}, testOpen, nil)
	require.ErrorIs(t, err, ErrMovedAt)
	assert.Contains(t, err.Error(), "--attribute up-a:GLACIER_IR=TIME --note TEXT attributes it by hand")
}

// TestManager_ReconcileWritesAFirstSighting: an --apply run whose only
// change is a first sighting writes it, and a dry run doesn't; a run after
// writes nothing.
func TestManager_ReconcileWritesAFirstSighting(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second)
	entries, listings := uncountedAt(at)
	s, _ := localTestStore(t)
	seedAccrual(t, s, entries...)
	req := ReconcileRequest{At: at, MinAge: DefaultReconcileMinAge, Listings: listings}

	rep, err := testManager(t, s, nil).Reconcile(ctx, req, false)
	require.NoError(t, err)
	assert.Equal(t, 1, rep.SightingsRecorded)
	assert.False(t, rep.Written)
	assert.Empty(t, testManager(t, s, nil).AccrualLedger().Sightings, "a dry run writes nothing")

	rep, err = testManager(t, s, nil).Reconcile(ctx, req, true)
	require.NoError(t, err)
	assert.Empty(t, rep.Changes)
	assert.True(t, rep.Written, "the first sighting alone is written")
	got := testManager(t, s, nil).AccrualLedger().Sightings
	require.Len(t, got, 1)
	assert.Equal(t, at, got[0].At.UTC())

	req.At = at.Add(time.Minute)
	rep, err = testManager(t, s, nil).Reconcile(ctx, req, true)
	require.NoError(t, err)
	assert.False(t, rep.Written, "kept as it is: nothing written")
}
