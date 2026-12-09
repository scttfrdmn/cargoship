package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
