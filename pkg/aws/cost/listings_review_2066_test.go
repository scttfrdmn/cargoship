package cost

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2066 review, round 1: the listing record keeps, for each upload stored
// where it was listed, when a listing first found it there and the listing
// before, which found none of it, so a later listing that finds it there
// doesn't end the bound; the record a run uses is read before its listings;
// a class any of whose objects was rewritten is bounded by the listing; a
// record that isn't written still reports what the ledger got; and one that
// can't be read doesn't stop a dry run.

// boundCase is a GLACIER_IR entry "a" of "up-a" at testLocation, recorded
// 40 days before at, and the copy of its data S3 Replication makes, which
// keeps the LastModified of what it copies, written a minute before the
// record.
type boundCase struct {
	at, t0, t1 time.Time
	a          AccrualEntry
	copy       ListedUpload
}

func newBoundCase() boundCase {
	at := time.Now().UTC().Truncate(time.Second)
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	a.Start, a.AccrueFrom = at.AddDate(0, 0, -40), at.AddDate(0, 0, -40)
	written := a.Start.Add(-time.Minute)
	return boundCase{at: at, t0: at.AddDate(0, 0, -10), t1: at.AddDate(0, 0, -5), a: a,
		copy: movedUploadAt(dataIn("GLACIER_IR", gib, 1), written, written)}
}

// run is a reconcile of p's project (every project's for ""), at at, that
// lists testLocation and movedTo, finding src and dst of "up-a" there (none
// for a zero ListedUpload), with --apply.
func (c boundCase) run(t *testing.T, s BudgetStore, project string, adopt bool, at time.Time, src, dst ListedUpload) ReconcileReport {
	t.Helper()
	of := func(u ListedUpload) map[string]ListedUpload {
		if len(u.Data) == 0 && !u.Manifest {
			return nil
		}
		return map[string]ListedUpload{"up-a": u}
	}
	rep, err := reconcileStarted(t, s, ReconcileRequest{Project: project, Adopt: adopt, At: at, MinAge: DefaultReconcileMinAge,
		Given: []string{movedTo}, Listings: []ReconcileListing{listingAt(testLocation, of(src)), listingAt(movedTo, of(dst))}}, true)
	require.NoError(t, err)
	return rep
}

// TestManager_ABoundOutlivesTheListingsThatFindTheCopy: a run with --apply
// at t0 lists movedTo and finds none of "up-a" there. Then S3 Replication
// copies it there, and a run with --apply at t1 lists movedTo and finds it:
// a run without --adopt, another project's run, the project's own run with
// --adopt while the move waits for its final manifest, or a run made
// before the source was deleted, which finds the copy beside it. Before,
// that run recorded movedTo holding "up-a", and the project's later run
// with --adopt found it there already and booked nothing (replica). Now
// the record keeps the listing at t0 as the upload's last absence there,
// so that run opens the copy from t0, the later of it and the copy's
// LastModified, and closes "a" at its snapshot.
func TestManager_ABoundOutlivesTheListingsThatFindTheCopy(t *testing.T) {
	for name, mk := range listingStores(t) {
		for _, tc := range []struct {
			name     string
			project  string
			adopt    bool
			src, dst func(c boundCase) ListedUpload
		}{
			{name: "a run without --adopt", dst: func(c boundCase) ListedUpload { return c.copy }},
			{name: "another project's run", project: "q", dst: func(c boundCase) ListedUpload { return c.copy }},
			{name: "a waiting move", project: "p", adopt: true, dst: func(c boundCase) ListedUpload {
				u := c.copy
				u.Manifest = false // not yet copied
				return u
			}},
			{name: "the copy beside its source", src: func(c boundCase) ListedUpload { return c.copy },
				dst: func(c boundCase) ListedUpload { return c.copy }},
		} {
			t.Run(name+" "+tc.name, func(t *testing.T) {
				s, ls, _ := mk(t)
				c := newBoundCase()
				seedAccrual(t, s, c.a)
				c.run(t, s, "", false, c.t0, c.copy, ListedUpload{})

				src := ListedUpload{}
				if tc.src != nil {
					src = tc.src(c)
				}
				rep := c.run(t, s, tc.project, tc.adopt, c.t1, src, tc.dst(c))
				assert.Empty(t, rep.Changes, "the run at t1 books nothing")
				got, err := ls.loadListings()
				require.NoError(t, err)
				assert.Equal(t, []ListingUpload{{Upload: "up-a", FirstListedAt: c.t1, LastAbsentAt: c.t0}}, got[movedTo].Uploads,
					"found at t1, absent at t0")

				rep = c.run(t, s, "p", true, c.at, ListedUpload{}, c.copy)
				require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep), "%+v", rep.Skipped)
				assert.Equal(t, c.at, rep.Changes[0].At, "closed at the snapshot, which errs high")
				assert.Equal(t, c.t0, rep.Changes[1].At, "opened from the upload's last absence there")
				assert.Contains(t, rep.Changes[1].Detail, fmt.Sprintf("listed %q at %s and found none of its upload", movedTo, c.t0.Format(time.RFC3339)))
			})
		}
	}
}

// TestManager_TheFirstListingRecordedFindingTheUploadBoundsNothing: where
// the first listing of movedTo recorded found "up-a" there already, no
// recorded listing found none of it, so nothing bounds when the copy was
// made: a later run with --adopt books nothing, saying so, as many runs
// as list it since.
func TestManager_TheFirstListingRecordedFindingTheUploadBoundsNothing(t *testing.T) {
	for name, mk := range listingStores(t) {
		t.Run(name, func(t *testing.T) {
			s, ls, _ := mk(t)
			c := newBoundCase()
			seedAccrual(t, s, c.a)
			c.run(t, s, "", false, c.t0, c.copy, c.copy)
			c.run(t, s, "", false, c.t1, c.copy, c.copy)
			got, err := ls.loadListings()
			require.NoError(t, err)
			require.Equal(t, []ListingUpload{{Upload: "up-a", FirstListedAt: c.t0}}, got[movedTo].Uploads, "no absence")

			rep := c.run(t, s, "p", true, c.at, ListedUpload{}, c.copy)
			assert.Empty(t, rep.Changes)
			sk := skipOf(rep, "a")
			require.NotNil(t, sk)
			assert.Equal(t, ReconcileReplica, sk.Code)
			assert.Contains(t, sk.Reason, fmt.Sprintf("the first listing of %q that a reconcile with --apply recorded, at %s, found the upload there already",
				movedTo, c.t0.Format(time.RFC3339)))
		})
	}
}

// TestManager_ARecordWrittenAfterTheRunBeganBoundsNothing (M1): a run reads
// the listing record when it begins, before its listings. One another run
// records after that, of movedTo a minute before this run's snapshot,
// finding none of "up-a", may have listed movedTo after this run did and
// after the copy this run found there was deleted, so it doesn't bound
// this run's move, which would date the copy after it was made and err
// low.
func TestManager_ARecordWrittenAfterTheRunBeganBoundsNothing(t *testing.T) {
	for name, mk := range listingStores(t) {
		t.Run(name, func(t *testing.T) {
			s, ls, _ := mk(t)
			c := newBoundCase()
			seedAccrual(t, s, c.a)
			m := testManager(t, s, nil)
			start := m.StartReconcile()
			recorded(t, ls, []listingSeen{{location: movedTo, at: c.at.Add(-time.Minute)}}) // another run's

			rep, err := m.Reconcile(context.Background(), ReconcileRequest{Project: "p", Adopt: true, At: c.at, MinAge: DefaultReconcileMinAge,
				Given: []string{movedTo}, Start: start,
				Listings: []ReconcileListing{listingAt(testLocation, nil), listingAt(movedTo, map[string]ListedUpload{"up-a": c.copy})}}, true)
			require.NoError(t, err)
			assert.Empty(t, rep.Changes, "no move is booked")
			sk := skipOf(rep, "a")
			require.NotNil(t, sk)
			assert.Equal(t, ReconcileReplica, sk.Code)
			assert.Contains(t, sk.Reason, fmt.Sprintf("no reconcile with --apply recorded a listing of %q before this one", movedTo))
		})
	}
}

// TestManager_AnUploadsTimesAreWorkedOutAsTheWriteReadsTheRecord: a run
// that began with no record of movedTo, while another run then recorded a
// listing of it at t0 that found none of "up-a", records "up-a" there as
// last absent at t0, the record as its write read it, not as the run
// began, which would leave it with no absence, bounding nothing.
func TestManager_AnUploadsTimesAreWorkedOutAsTheWriteReadsTheRecord(t *testing.T) {
	for name, mk := range listingStores(t) {
		t.Run(name, func(t *testing.T) {
			s, ls, _ := mk(t)
			c := newBoundCase()
			seedAccrual(t, s, c.a)
			m := testManager(t, s, nil)
			start := m.StartReconcile()
			recorded(t, ls, []listingSeen{{location: movedTo, at: c.t0}}) // another run's

			_, err := m.Reconcile(context.Background(), ReconcileRequest{At: c.t1, MinAge: DefaultReconcileMinAge, Given: []string{movedTo}, Start: start,
				Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": c.copy}),
					listingAt(movedTo, map[string]ListedUpload{"up-a": c.copy})}}, true)
			require.NoError(t, err)
			got, err := ls.loadListings()
			require.NoError(t, err)
			assert.Equal(t, []ListingUpload{{Upload: "up-a", FirstListedAt: c.t1, LastAbsentAt: c.t0}}, got[movedTo].Uploads)
		})
	}
}

// TestPlanReconcile_ARecordedPresenceKeepsItsBound: a record of movedTo
// that found "up-a" there at t1, last absent at t0, bounds its move from
// t0, and --moved-at before t0 is refused.
func TestPlanReconcile_ARecordedPresenceKeepsItsBound(t *testing.T) {
	t0, t1 := daysBefore(20), daysBefore(10)
	a, listings := replicatedA()
	listed := map[string]ListingRecord{movedTo: {Location: movedTo, At: t1,
		Uploads: []ListingUpload{{Upload: "up-a", FirstListedAt: t1, LastAbsentAt: t0}}}}
	_, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings, listed: listed}, a)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, t0, rep.Changes[1].At)

	_, rep = planOf(t, ReconcileRequest{Project: "p", Listings: listings, listed: listed}, a)
	require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
	assert.Contains(t, rep.Skipped[0].Reason, fmt.Sprintf("found none of it there (%q at %s)", movedTo, t0.Format(time.RFC3339)))
	assert.Contains(t, rep.Skipped[0].Reason, "Later listings keep that bound while the upload's data stays there")

	req := ReconcileRequest{Project: "p", Adopt: true, Listings: listings, listed: listed, MovedAt: map[string]time.Time{"up-a": daysBefore(25)}}
	_, _, err := planReconcile(AccrualLedger{Entries: []AccrualEntry{a}}, withAt(req), testOpen, nil)
	require.ErrorIs(t, err, ErrMovedAt)
	assert.Contains(t, err.Error(), fmt.Sprintf("before %s, when a reconcile with --apply listed %q and found none of the upload there", t0.Format(time.RFC3339), movedTo))
}

// TestPlanReconcile_AClassWithAnyObjectRewrittenIsBoundedByTheListing (L1):
// a class whose earliest object there is as old as the entries' data, but
// whose latest was last modified after it was written, was rewritten there
// after the copy, in part, and its earliest LastModified may be a copy made
// after its own source's: it is opened from the listing, which errs high,
// not from that LastModified, which may err low.
func TestPlanReconcile_AClassWithAnyObjectRewrittenIsBoundedByTheListing(t *testing.T) {
	t0 := daysBefore(60)
	written := daysBefore(40).Add(-time.Minute)
	a, _ := replicatedA()
	listings := movedFrom(movedUploadAt(dataIn("GLACIER_IR", gib, 2), written, daysBefore(1)))
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings, listed: listingOfMovedTo(t0)}, a)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	o := movedOpened(out)
	require.Len(t, o, 1)
	assert.Equal(t, t0, o[0].Start, "the listing, not the earliest LastModified")
	assert.Contains(t, rep.Changes[1].Detail, `some of its data here in "GLACIER_IR" was last modified after its entries' data was written`)
	assert.Contains(t, rep.Changes[1].Detail, "as late as "+daysBefore(1).Format(time.RFC3339))
}

// TestManager_AnUnreadableListingRecordDoesntStopADryRun (L3): a dry run
// whose listing record can't be read is bounded by no listing, and says
// why; a run with --apply is refused, saying that moving the record aside
// is safe, and writes nothing: "g", whose upload is gone, stays open
// (#2066 review, round 2). Before, a run with --apply that went ahead
// wrote the ledger and then failed on the record, which no assertion saw.
func TestManager_AnUnreadableListingRecordDoesntStopADryRun(t *testing.T) {
	for name, mk := range listingStores(t) {
		t.Run(name, func(t *testing.T) {
			s, _, write := mk(t)
			c := newBoundCase()
			g := locatedEntry("g", "p", config.StorageClassStandard, gib, gib, 1)
			g.Start, g.AccrueFrom = c.at.AddDate(0, 0, -3), c.at.AddDate(0, 0, -3)
			seedAccrual(t, s, c.a, g)
			write([]byte(`{`))
			req := ReconcileRequest{Project: "p", Adopt: true, At: c.at, MinAge: DefaultReconcileMinAge, Given: []string{movedTo},
				Listings: []ReconcileListing{listingAt(testLocation, nil), listingAt(movedTo, map[string]ListedUpload{"up-a": c.copy})}}
			rep, err := reconcileStarted(t, s, req, false)
			require.NoError(t, err)
			assert.Contains(t, rep.ListingRecordUnread, "moving it aside loses what it records")
			assert.Zero(t, rep.ListingsRecorded, "--apply records nothing")
			require.NotNil(t, skipOf(rep, "a"))
			assert.Equal(t, ReconcileReplica, skipOf(rep, "a").Code)
			assert.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep), "what --apply would write, were it not refused")

			_, err = reconcileStarted(t, s, req, true)
			require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
			assert.NotErrorIs(t, err, ErrListingsNotRecorded, "refused before the ledger is written")
			assert.Contains(t, err.Error(), "moving it aside loses what it records")
			assert.Empty(t, storedEntry(t, s, "g").Closes, "the ledger is as it was")
		})
	}
}
