package cost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2029: the listing record, its own document beside the accrual ledger,
// which only reconcile reads and writes.

// listingStores is a local store and an S3 one, each with its listing
// store, and a way to write the record's raw bytes.
func listingStores(t *testing.T) map[string]func(t *testing.T) (BudgetStore, listingStore, func([]byte)) {
	return map[string]func(t *testing.T) (BudgetStore, listingStore, func([]byte)){
		"local": func(t *testing.T) (BudgetStore, listingStore, func([]byte)) {
			s, _ := localTestStore(t)
			ls := accrualStoreFor(s).(listingStore)
			return s, ls, func(b []byte) { require.NoError(t, os.WriteFile(listingsSibling(s.path), b, 0o600)) }
		},
		"s3": func(t *testing.T) (BudgetStore, listingStore, func([]byte)) {
			isolateBudgetStore(t)
			f := newFakeS3()
			s := newTestS3Store(f)
			a := accrualStoreFor(s).(*s3AccrualStore)
			return s, a, func(b []byte) {
				_, err := f.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(a.bucket), Key: aws.String(a.listingsKey()), Body: bytes.NewReader(b)})
				require.NoError(t, err)
			}
		},
	}
}

// TestListingStores_KeepTheLatestListingOfEachLocation: an absent record is
// none; a record reads back; a later listing of a location replaces it, an
// earlier one doesn't, and other locations are kept.
func TestListingStores_KeepTheLatestListingOfEachLocation(t *testing.T) {
	t1 := reconcileAt.Add(-48 * time.Hour)
	t2 := reconcileAt.Add(-24 * time.Hour)
	for name, mk := range listingStores(t) {
		t.Run(name, func(t *testing.T) {
			_, ls, _ := mk(t)
			got, err := ls.loadListings()
			require.NoError(t, err)
			assert.Empty(t, got)

			require.NoError(t, ls.recordListings([]ListingRecord{
				{Location: movedTo, At: t1, Uploads: []string{"up-a", "up-b"}},
				{Location: testLocation, At: t1},
			}))
			require.NoError(t, ls.recordListings([]ListingRecord{{Location: movedTo, At: t2, Uploads: []string{"up-c"}}}))
			require.NoError(t, ls.recordListings([]ListingRecord{{Location: testLocation, At: t1.Add(-time.Hour), Uploads: []string{"up-x"}}}))
			got, err = ls.loadListings()
			require.NoError(t, err)
			assert.Equal(t, map[string]ListingRecord{
				movedTo:      {Location: movedTo, At: t2, Uploads: []string{"up-c"}},
				testLocation: {Location: testLocation, At: t1},
			}, got)
		})
	}
}

// TestListingStores_RefuseARecordTheyCantRead: a record that doesn't parse
// or isn't in form is refused as corrupt, and never written over; one a
// newer cargoship wrote says so.
func TestListingStores_RefuseARecordTheyCantRead(t *testing.T) {
	for name, mk := range listingStores(t) {
		for doc, want := range map[string]error{
			`{`:                ErrBudgetStoreCorrupt,
			`{"listings": []}`: ErrBudgetStoreCorrupt,
			`{"format": 2}`:    errAccrualNewerFormat,
			`{"format": 1, "listings": [{"location": "s3://m/x/", "at": "2027-01-01T00:00:00Z"}]}`:                                                        ErrBudgetStoreCorrupt,
			`{"format": 1, "listings": [{"location": "s3://m/x", "at": "0001-01-01T00:00:00Z"}]}`:                                                         ErrBudgetStoreCorrupt,
			`{"format": 1, "listings": [{"location": "s3://m/x", "at": "2027-01-01T00:00:00Z", "uploads": ["b", "a"]}]}`:                                  ErrBudgetStoreCorrupt,
			`{"format": 1, "listings": [{"location": "s3://m/x", "at": "2027-01-01T00:00:00Z", "uploads": ["a", "a"]}]}`:                                  ErrBudgetStoreCorrupt,
			`{"format": 1, "listings": [{"location": "s3://m/x", "at": "2027-01-01T00:00:00Z", "uploads": [""]}]}`:                                        ErrBudgetStoreCorrupt,
			`{"format": 1, "listings": [{"location": "s3://m/x", "at": "2027-01-01T00:00:00Z"}, {"location": "s3://m/x", "at": "2027-01-02T00:00:00Z"}]}`: ErrBudgetStoreCorrupt,
			`{"format": 1, "listings": [{"location": "s3://n/x", "at": "2027-01-01T00:00:00Z"}, {"location": "s3://m/x", "at": "2027-01-02T00:00:00Z"}]}`: ErrBudgetStoreCorrupt,
		} {
			t.Run(name+" "+doc, func(t *testing.T) {
				_, ls, write := mk(t)
				write([]byte(doc))
				_, err := ls.loadListings()
				require.ErrorIs(t, err, want)
				require.ErrorIs(t, ls.recordListings([]ListingRecord{{Location: movedTo, At: reconcileAt}}), want, "never written over")
			})
		}
	}
}

// racingS3 is an S3 whose first PUT of key finds another writer's record
// there first: it writes other, then refuses the PUT, as S3 would its
// If-Match.
type racingS3 struct {
	*fakeS3
	key   string
	other []byte
	raced bool
}

func (r *racingS3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if aws.ToString(in.Key) == r.key && !r.raced {
		r.raced = true
		if _, err := r.fakeS3.PutObject(ctx, &s3.PutObjectInput{Bucket: in.Bucket, Key: in.Key, Body: bytes.NewReader(r.other)}); err != nil {
			return nil, err
		}
		return nil, preconditionErr()
	}
	return r.fakeS3.PutObject(ctx, in, opts...)
}

// TestS3ListingStore_MergesARacingRecord: a record another run saved
// between this one's read and its write is merged, location by location,
// keeping the later listing of each, not overwritten.
func TestS3ListingStore_MergesARacingRecord(t *testing.T) {
	isolateBudgetStore(t)
	f := newFakeS3()
	s := newTestS3Store(f)
	a := accrualStoreFor(s).(*s3AccrualStore)
	other, err := encodeListings(map[string]ListingRecord{
		testLocation: {Location: testLocation, At: reconcileAt, Uploads: []string{"up-a"}},
		movedTo:      {Location: movedTo, At: reconcileAt.Add(-time.Hour)},
	})
	require.NoError(t, err)
	a.client = &racingS3{fakeS3: f, key: a.listingsKey(), other: other}
	require.NoError(t, a.recordListings([]ListingRecord{
		{Location: movedTo, At: reconcileAt, Uploads: []string{"up-b"}},
		{Location: testLocation, At: reconcileAt.Add(-time.Hour)},
	}))
	got, err := a.loadListings()
	require.NoError(t, err)
	assert.Equal(t, map[string]ListingRecord{
		testLocation: {Location: testLocation, At: reconcileAt, Uploads: []string{"up-a"}},
		movedTo:      {Location: movedTo, At: reconcileAt, Uploads: []string{"up-b"}},
	}, got)
}

// TestManager_ReconcileRecordsWhatItListed: a dry run records nothing, but
// says how many locations --apply records; a run with --apply records each
// location it listed in full, at its snapshot, with each upload that stores
// data there (a manifest alone isn't the upload stored), and not one S3
// says is missing, whose older record is kept; a later run replaces each.
// The ledger load a budget gate makes reads none of it.
func TestManager_ReconcileRecordsWhatItListed(t *testing.T) {
	ctx := context.Background()
	const missing = "s3://n/x"
	at := time.Now().UTC().Truncate(time.Second)
	for name, mk := range listingStores(t) {
		t.Run(name, func(t *testing.T) {
			s, ls, _ := mk(t)
			e := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
			e.Start, e.AccrueFrom = at.AddDate(0, 0, -3), at.AddDate(0, 0, -3)
			seedAccrual(t, s, e)
			stored := movedUploadAt(dataIn("STANDARD", gib, 1), e.Start, e.Start)
			req := func(at time.Time, gone bool) ReconcileRequest {
				return ReconcileRequest{At: at, MinAge: DefaultReconcileMinAge, Given: []string{movedTo, missing}, Listings: []ReconcileListing{
					listingAt(testLocation, map[string]ListedUpload{"up-a": stored}),
					listingAt(movedTo, map[string]ListedUpload{"up-c": stored, "up-b": {Manifest: true}}),
					{Location: missing, Region: "us-east-1", BucketMissing: gone, Uploads: map[string]ListedUpload{}},
				}}
			}
			rep, err := testManager(t, s, nil).Reconcile(ctx, req(at.Add(-2*time.Hour), false), false)
			require.NoError(t, err)
			assert.Equal(t, 3, rep.ListingsRecorded, "what --apply records")
			got, err := ls.loadListings()
			require.NoError(t, err)
			assert.Empty(t, got, "a dry run records nothing")

			rep, err = testManager(t, s, nil).Reconcile(ctx, req(at.Add(-2*time.Hour), false), true)
			require.NoError(t, err)
			assert.Equal(t, 3, rep.ListingsRecorded)
			assert.False(t, rep.Written, "the ledger had nothing to change")
			got, err = ls.loadListings()
			require.NoError(t, err)
			t1 := at.Add(-2 * time.Hour)
			assert.Equal(t, map[string]ListingRecord{
				testLocation: {Location: testLocation, At: t1, Uploads: []string{"up-a"}},
				movedTo:      {Location: movedTo, At: t1, Uploads: []string{"up-c"}},
				missing:      {Location: missing, At: t1},
			}, got)

			rep, err = testManager(t, s, nil).Reconcile(ctx, req(at, true), true)
			require.NoError(t, err)
			assert.Equal(t, 2, rep.ListingsRecorded, "a bucket S3 says is missing isn't recorded")
			got, err = ls.loadListings()
			require.NoError(t, err)
			assert.Equal(t, at, got[testLocation].At)
			assert.Equal(t, at, got[movedTo].At)
			assert.Equal(t, t1, got[missing].At, "its older record is kept")

			l := testManager(t, s, nil).AccrualLedger()
			assert.Len(t, l.Entries, 1, "the ledger is as it was")
		})
	}
}

// TestManager_AnEarlierListingBoundsALaterMove: end to end, a run with
// --apply that lists movedTo, with --location, before "up-a" is replicated
// there records that none of it was; a later run of p with --adopt books
// the move, opening the copy from that listing and closing "a" at its own
// snapshot.
func TestManager_AnEarlierListingBoundsALaterMove(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second)
	t0 := at.AddDate(0, 0, -10)
	for name, mk := range listingStores(t) {
		t.Run(name, func(t *testing.T) {
			s, _, _ := mk(t)
			a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			a.Start, a.AccrueFrom = at.AddDate(0, 0, -40), at.AddDate(0, 0, -40)
			seedAccrual(t, s, a)
			written := a.Start.Add(-time.Minute)
			copy := movedUploadAt(dataIn("GLACIER_IR", gib, 1), written, written)
			_, err := testManager(t, s, nil).Reconcile(ctx, ReconcileRequest{At: t0, MinAge: DefaultReconcileMinAge, Given: []string{movedTo},
				Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": copy}), listingAt(movedTo, nil)}}, true)
			require.NoError(t, err)

			rep, err := testManager(t, s, nil).Reconcile(ctx, ReconcileRequest{Project: "p", Adopt: true, At: at, MinAge: DefaultReconcileMinAge,
				Given: []string{movedTo}, Listings: []ReconcileListing{listingAt(testLocation, nil), listingAt(movedTo, map[string]ListedUpload{"up-a": copy})}}, true)
			require.NoError(t, err)
			require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
			assert.Equal(t, at, rep.Changes[0].At)
			assert.Equal(t, t0, rep.Changes[1].At)
			assert.True(t, rep.Written)
		})
	}
}

// failingListings is an accrual store whose listing record can be read but
// not written.
type failingListings struct {
	accrualStore
	listingStore
}

func (failingListings) recordListings([]ListingRecord) error {
	return errors.New("the store went away")
}

// TestManager_AListingRecordThatIsntWrittenFailsTheRun: a run with --apply
// whose ledger is written but whose listing record isn't fails (exit 1),
// saying so; the ledger stays written, and the next move is bounded by the
// older record.
func TestManager_AListingRecordThatIsntWrittenFailsTheRun(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second)
	s, _ := localTestStore(t)
	e := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	e.Start, e.AccrueFrom = at.AddDate(0, 0, -3), at.AddDate(0, 0, -3)
	seedAccrual(t, s, e)
	ls := accrualStoreFor(s).(listingStore)
	require.NoError(t, ls.recordListings([]ListingRecord{{Location: testLocation, At: at.Add(-48 * time.Hour)}}))

	m := testManager(t, s, nil)
	m.accrual.store = failingListings{accrualStore: m.accrual.store, listingStore: m.accrual.store.(listingStore)}
	_, err := m.Reconcile(ctx, goneRequest(at), true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the accrual ledger was written")
	assert.Contains(t, err.Error(), "but the listing record wasn't, so a later move made by S3 Replication is bounded by an earlier listing, or none")
	assert.Len(t, storedEntry(t, s, e.ID).Closes, 1, "the ledger stays written")
	got, err := ls.loadListings()
	require.NoError(t, err)
	assert.Equal(t, at.Add(-48*time.Hour), got[testLocation].At, "the older record")
}

// TestListingsSibling: the record's file is beside the ledger's.
func TestListingsSibling(t *testing.T) {
	dir := t.TempDir()
	assert.Equal(t, filepath.Join(dir, "budgets.accrual-listings.json"), listingsSibling(filepath.Join(dir, "budgets.json")))
	assert.Equal(t, filepath.Join(dir, "budgets.accrual-listings.json"), listingsSibling(filepath.Join(dir, "budgets")))
}
