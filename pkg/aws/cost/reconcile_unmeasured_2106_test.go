package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2106 delta review: a listing that finds an upload but can't count it
// whole (Unmeasured) gives it no data, its manifest alone. The planner's
// holders and the listing record took no data to mean none of the upload
// stored there.

// unmeasuredWhy is why a listing counts none of boundCase's copy.
const unmeasuredWhy = "it can't be counted whole"

// unmeasuredCopy is boundCase's copy as a listing finds it when it can't
// count it whole: its manifest, and why.
func unmeasuredCopy() ListedUpload {
	return ListedUpload{Manifest: true, Unmeasured: unmeasuredWhy}
}

// TestManager_AnUploadLeftUnmeasuredElsewhereKeepsItsEntryOpen pins M1. None
// of "up-a" is stored where its entry is recorded, or that bucket is gone,
// and movedTo holds it, but can't count it. The entry was closed gone, or
// bucket_gone, booking a deletion of data that may have been moved there,
// which no run then adopts. With a copy movedTo counts, it stays open
// (replica). It stays open now, naming where its upload is and why that
// isn't counted, and a run with --adopt books no move either.
func TestManager_AnUploadLeftUnmeasuredElsewhereKeepsItsEntryOpen(t *testing.T) {
	for _, tc := range []struct {
		name              string
		adopt, bucketGone bool
	}{
		{name: "a run"},
		{name: "a run with --adopt", adopt: true},
		{name: "its bucket gone", bucketGone: true},
		{name: "its bucket gone, with --adopt", adopt: true, bucketGone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := localTestStore(t)
			c := newBoundCase()
			seedAccrual(t, s, c.a)
			req := ReconcileRequest{Project: "p", Adopt: tc.adopt, At: c.at, MinAge: DefaultReconcileMinAge, Given: []string{movedTo},
				Listings: []ReconcileListing{listingAt(testLocation, nil), listingAt(movedTo, map[string]ListedUpload{"up-a": unmeasuredCopy()})}}
			if tc.bucketGone {
				req.Listings[0].BucketMissing, req.BucketsGone = true, []string{"b"}
			}
			rep, err := reconcileStarted(t, s, req, true)
			require.NoError(t, err)
			assert.Empty(t, rep.Changes, "nothing is booked")
			sk := skipOf(rep, "a")
			require.NotNil(t, sk, "%+v", rep)
			assert.Equal(t, ReconcileManifestOnly, sk.Code, sk.Reason)
			assert.Contains(t, sk.Reason, `its upload is stored under "`+movedTo+`", where reconcile counts none of it: `+unmeasuredWhy)
		})
	}
}

// TestManager_TheListingRecordHoldsAnUploadItLeftUnmeasured pins L1. A run
// with --apply at t0 finds "up-a" at movedTo, but can't count it. The record
// left it out, so a later run that counts it there took t0 as its last
// absence, and opened the copy from t0, though it was stored 30 days before:
// that errs low. The record has it found at t0 now, and nothing bounds the
// copy (replica).
func TestManager_TheListingRecordHoldsAnUploadItLeftUnmeasured(t *testing.T) {
	for name, mk := range listingStores(t) {
		t.Run(name, func(t *testing.T) {
			s, ls, _ := mk(t)
			c := newBoundCase()
			seedAccrual(t, s, c.a)
			c.run(t, s, "", false, c.t0, c.copy, unmeasuredCopy())
			got, err := ls.loadListings()
			require.NoError(t, err)
			assert.Equal(t, []ListingUpload{{Upload: "up-a", FirstListedAt: c.t0}}, got[movedTo].Uploads, "found at t0, though not counted")

			rep := c.run(t, s, "p", true, c.at, ListedUpload{}, c.copy)
			assert.Empty(t, rep.Changes, "nothing bounds the copy")
			sk := skipOf(rep, "a")
			require.NotNil(t, sk, "%+v", rep)
			assert.Equal(t, ReconcileReplica, sk.Code, sk.Reason)
		})
	}
}

// TestPlanReconcile_AnUnmeasuredCopyWithItsOwnEntriesClosesTheGroupsGone
// pins the delta review's round 2, L1, with #1979 review round 2's rule: a
// location that holds an upload where an open entry of the group's project
// is recorded knows the upload is there, so the group's data is gone, not
// moved there (movedCandidates). heldUnmeasured didn't apply it, so "a",
// recorded where none of "up-a" is stored, or in a bucket confirmed gone,
// stayed open beside "b", recorded at movedTo, both counting the one copy
// for as long as movedTo leaves it unmeasured. It closes as it does for a
// copy counted there.
func TestPlanReconcile_AnUnmeasuredCopyWithItsOwnEntriesClosesTheGroupsGone(t *testing.T) {
	for _, tc := range []struct {
		name       string
		copy       ListedUpload
		bucketGone bool
		code       ReconcileCode // a's
	}{
		{name: "a copy counted", copy: movedUploadAt(dataIn("GLACIER_IR", gib, 1), recordedAt, recordedAt), code: ReconcileGone},
		{name: "a copy unmeasured", copy: unmeasuredCopy(), code: ReconcileGone},
		{name: "a copy counted, its bucket gone", copy: movedUploadAt(dataIn("GLACIER_IR", gib, 1), recordedAt, recordedAt),
			bucketGone: true, code: ReconcileBucketGone},
		{name: "a copy unmeasured, its bucket gone", copy: unmeasuredCopy(), bucketGone: true, code: ReconcileBucketGone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			a.UploadID = "up-a"
			b := a
			b.ID, b.Location = "b", movedTo
			req := ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{}),
				listingAt(movedTo, map[string]ListedUpload{"up-a": tc.copy})}}
			if tc.bucketGone {
				req.Listings[0].BucketMissing, req.BucketsGone = true, []string{"b"}
			}
			_, rep := planOf(t, req, a, b)
			var codes []ReconcileCode
			for _, c := range rep.Changes {
				if c.EntryID == "a" {
					codes = append(codes, c.Code)
				}
				assert.NotEqual(t, "b", c.EntryID, "b is left: %+v", c)
			}
			assert.Equal(t, []ReconcileCode{tc.code}, codes, "a's data is gone, not moved: %+v", rep.Skipped)
			assert.Nil(t, skipOf(rep, "a"))
			if tc.copy.Unmeasured != "" {
				sk := skipOf(rep, "b")
				require.NotNil(t, sk)
				assert.Equal(t, ReconcileManifestOnly, sk.Code)
			}
		})
	}
}

// TestPlanReconcile_AnUploadUnmeasuredWithoutItsManifestIsntGone pins the
// delta review's round 2 nit: an upload a listing leaves unmeasured where
// its entry is recorded is manifest_only, with its reason, whatever else the
// listing found of it. With no manifest or other object listed, it was
// closed gone. The lister sets Unmeasured only on an upload with a final
// manifest, so this guards a lister that doesn't.
func TestPlanReconcile_AnUploadUnmeasuredWithoutItsManifestIsntGone(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	a.UploadID = "up-a"
	_, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{
		"up-a": {Unmeasured: unmeasuredWhy}})}}, a)
	assert.Empty(t, rep.Changes)
	sk := skipOf(rep, "a")
	require.NotNil(t, sk, "%+v", rep)
	assert.Equal(t, ReconcileManifestOnly, sk.Code)
	assert.Equal(t, unmeasuredWhy, sk.Reason)
}

// TestPlanReconcile_AnUnmeasuredRunKeepsAFirstSighting pins the delta
// review's round 2, L2. sweepSightings removed a #2036 first sighting where
// the listing gave its class no data, as it gives none of an upload it
// leaves unmeasured. So a run that couldn't count the copy erased it, and
// the next that could recorded it again, at its own snapshot: --attribute's
// bound and the adoption's date moved later, which errs low. An unmeasured
// run keeps it: its classes can't be known, so keeping it errs high.
func TestPlanReconcile_AnUnmeasuredRunKeepsAFirstSighting(t *testing.T) {
	entries, listings := uncountedAt(reconcileAt)
	seen, rep := planLedger(t, AccrualLedger{Entries: entries}, ReconcileRequest{Listings: listings})
	require.Equal(t, 1, rep.SightingsRecorded)

	unmeasured := movedFrom(unmeasuredCopy())
	kept, rep := planLedger(t, seen, ReconcileRequest{At: reconcileAt.Add(24 * time.Hour), Listings: unmeasured})
	assert.Zero(t, rep.SightingsRemoved, "it can't be counted, not gone")
	assert.Equal(t, seen.Sightings, kept.Sightings)

	_, rep = planLedger(t, kept, ReconcileRequest{At: reconcileAt.Add(48 * time.Hour), Listings: listings})
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, reconcileAt, rep.Untracked[0].FirstListed, "first listed so at the first run")
	assert.Zero(t, rep.SightingsRecorded)
}
