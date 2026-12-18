package cost

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2066 review, round 2: what an unreadable listing record says to do, and
// what ListingsRecorded counts.

// listingsGetS3 is an S3 whose GetObject of key fails with err.
type listingsGetS3 struct {
	*fakeS3
	key string
	err error
}

func (f *listingsGetS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if aws.ToString(in.Key) == f.key {
		return nil, f.err
	}
	return f.fakeS3.GetObject(ctx, in, opts...)
}

// TestManager_AnUnreadableListingRecordSaysWhatToDo (N1, N2): a listing
// record that can't be read names the remedy for its cause, in a dry run's
// report and in the refusal of a run with --apply: upgrade, for one a newer
// cargoship wrote, which moving aside would lose; grant the access S3
// denied; retry a read that failed; and move a corrupt one aside, which is
// safe. And the dry run's replica reason says the record can't be read, not
// that no listing was recorded.
func TestManager_AnUnreadableListingRecordSaysWhatToDo(t *testing.T) {
	for _, tc := range []struct {
		name   string
		store  func(t *testing.T) BudgetStore
		remedy string
		aside  bool
	}{
		{"corrupt", func(t *testing.T) BudgetStore {
			s, _, write := listingStores(t)["local"](t)
			write([]byte(`{`))
			return s
		}, "moving it aside loses what it records", true},
		{"a newer cargoship's", func(t *testing.T) BudgetStore {
			s, _, write := listingStores(t)["s3"](t)
			write([]byte(`{"format": 3}`))
			return s
		}, "upgrade cargoship", false},
		{"denied", func(t *testing.T) BudgetStore { return failingListingsGet(t, accessDenied()) }, "grant that access", false},
		{"a failed read", func(t *testing.T) BudgetStore { return failingListingsGet(t, errors.New("connection reset")) }, "retry once", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.store(t)
			c := newBoundCase()
			seedAccrual(t, s, c.a)
			req := ReconcileRequest{Project: "p", Adopt: true, At: c.at, MinAge: DefaultReconcileMinAge, Given: []string{movedTo},
				Listings: []ReconcileListing{listingAt(testLocation, nil), listingAt(movedTo, map[string]ListedUpload{"up-a": c.copy})}}
			rep, err := reconcileStarted(t, s, req, false)
			require.NoError(t, err)
			assert.Contains(t, rep.ListingRecordUnread, tc.remedy)
			if !tc.aside {
				assert.NotContains(t, rep.ListingRecordUnread, "moving it aside loses what it records")
			}
			sk := skipOf(rep, "a")
			require.NotNil(t, sk)
			assert.Contains(t, sk.Reason, "the listing record can't be read, so no listing bounds when the copy there was made")
			assert.NotContains(t, sk.Reason, "no reconcile with --apply recorded a listing", "there is one; it can't be read")

			_, err = reconcileStarted(t, s, req, true)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.remedy)
		})
	}
}

// failingListingsGet is an S3 store whose listing record's read fails with
// err.
func failingListingsGet(t *testing.T, err error) BudgetStore {
	t.Helper()
	isolateBudgetStore(t)
	f := newFakeS3()
	key := accrualStoreFor(newTestS3Store(f)).(*s3AccrualStore).listingsKey()
	return newS3Store(context.Background(), &listingsGetS3{fakeS3: f, key: key, err: err}, "test-bucket", ".cargoship/", nil)
}

// TestManager_ListingsRecordedCountsWhatIsRecorded (N3): a location whose
// record is already of a later listing, another run's, isn't recorded, so
// it isn't counted, by a run with --apply or by a dry run, which counts
// against the record as it began. Before, every location listed was.
func TestManager_ListingsRecordedCountsWhatIsRecorded(t *testing.T) {
	for name, mk := range listingStores(t) {
		t.Run(name, func(t *testing.T) {
			s, ls, _ := mk(t)
			c := newBoundCase()
			seedAccrual(t, s, c.a)
			recorded(t, ls, []listingSeen{{location: movedTo, at: c.t1}}) // a later run's
			req := ReconcileRequest{At: c.t0, MinAge: DefaultReconcileMinAge, Given: []string{movedTo},
				Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": c.copy}), listingAt(movedTo, nil)}}
			rep, err := reconcileStarted(t, s, req, false)
			require.NoError(t, err)
			assert.Equal(t, 1, rep.ListingsRecorded, "what --apply records: testLocation alone")

			rep, err = reconcileStarted(t, s, req, true)
			require.NoError(t, err)
			assert.Equal(t, 1, rep.ListingsRecorded)
			got, err := ls.loadListings()
			require.NoError(t, err)
			assert.Equal(t, c.t1, got[movedTo].At, "the later listing stands")
			assert.Equal(t, c.t0, got[testLocation].At)
		})
	}
}
