package cost

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	substrate "github.com/scttfrdmn/substrate/emulator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3044 review, round 3: a hold settled by a record settled the other
// reservations of its upload by when it was settled, not by when the
// record was made, so one left after an earlier record, which may hold what
// its run stored since, was dropped; and a resume that took such a one in
// at its gate released it with its own. A hold's settle named no location,
// so it settled the upload's reservations at every location. And a record's
// time was its host's clock, compared with the store's, with 15 minutes'
// slack: a host further ahead settled what was written after its record.
// A record is dated by the store's clock now (AccrualEntry.StoreAt) where
// the store has one, an S3 store's Date, and by its host's, taken as a day
// earlier, where it hasn't, a local store's.

// settleStore is a budget store this round's tests run on, with the clock
// its times are by.
type settleStore struct {
	BudgetStore
	clock *pinnedClock
	// s3 is set for the S3 store, whose clock is its responses' Date, so a
	// record made on it is dated by the store's clock (StoreAt). A local
	// store's records are dated by this host's clock, which the test can't
	// pin, as each run's would be by its own.
	s3 bool
}

// forEachSettleStore runs test on a local store and, outside -short, on an
// S3 store on the Substrate emulator, each with a clock from from now.
func forEachSettleStore(t *testing.T, from time.Duration, test func(t *testing.T, s settleStore)) {
	t.Helper()
	for _, s3Store := range []bool{false, true} {
		t.Run(fmt.Sprintf("S3 store %v", s3Store), func(t *testing.T) {
			s := settleStore{clock: &pinnedClock{at: time.Now().UTC().Add(from)}, s3: s3Store}
			if s3Store {
				s.BudgetStore = clockedS3Store(t, s.clock)
			} else {
				s.BudgetStore, _ = localTestStore(t)
			}
			test(t, s)
		})
	}
}

// clockedS3Store is an S3 budget store on an in-process Substrate emulator,
// every response's Date clock's, through a proxy: the store's clock is the
// test's, and this host's isn't.
func clockedS3Store(t *testing.T, clock *pinnedClock) BudgetStore {
	t.Helper()
	return clockedS3StoreThen(t, clock, nil)
}

// clockedS3StoreThen is clockedS3Store with then, when not nil, run on each
// response after its Date is set (#3044 review, round 5), as a test's that
// answers a write that landed as one that failed.
func clockedS3StoreThen(t *testing.T, clock *pinnedClock, then func(*http.Response) error) BudgetStore {
	t.Helper()
	if testing.Short() {
		t.Skip("the Substrate emulator: not in -short")
	}
	isolateBudgetStore(t)
	ts := substrate.StartTestServer(t)
	target, err := url.Parse(ts.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(r *http.Response) error {
		r.Header.Set("Date", clock.now().UTC().Format(http.TimeFormat))
		if then != nil {
			return then(r)
		}
		return nil
	}
	ps := httptest.NewServer(proxy)
	t.Cleanup(ps.Close)
	client := s3.NewFromConfig(aws.Config{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(ps.URL),
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
	}, func(o *s3.Options) { o.UsePathStyle = true })
	_, err = client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String("settle-test")})
	require.NoError(t, err)
	return newS3Store(context.Background(), client, "settle-test", "team/", nil)
}

// manager is a fresh manager on s, on its clock, which an S3 store's skew
// is measured on.
func (s settleStore) manager(t *testing.T) *Manager {
	t.Helper()
	m := clockedManager(t, s.BudgetStore, s.clock)
	require.NoError(t, m.Reload())
	return m
}

// quota sets project p's volume quota on s to gb.
func (s settleStore) quota(t *testing.T, gb float64) {
	t.Helper()
	require.NoError(t, s.manager(t).SetProjectBudget("p", 0, gb, 0.8, 0.8))
}

// gate is a gate of a fresh manager on s for gb GiB of project p's upload.
func (s settleStore) gate(t *testing.T, upload string, gb int64) (*BudgetHold, error) {
	t.Helper()
	return s.manager(t).ReserveWindowBudgets("p", upload, volumeLoad(gb))
}

// record records gb GiB of project p's upload at location, by a fresh
// manager on s, and returns the record as that manager's ledger has it.
func (s settleStore) record(t *testing.T, upload string, gb int64, location string) UploadRecord {
	t.Helper()
	m := s.manager(t)
	recordUploadAt(t, m, "p", upload, gb, location)
	return m.UploadRecord("p", upload, location)
}

// held is the ids of the reservations s holds.
func (s settleStore) held(t *testing.T) []string {
	t.Helper()
	r, err := reservationStoreFor(s.BudgetStore).loadReservations(context.Background())
	require.NoError(t, err)
	var ids []string
	for _, res := range r.doc.Reservations {
		ids = append(ids, res.ID)
	}
	return ids
}

// TestBudgetHold_AnEarlierRecordDoesntSettleWhatAResumeTookIn is the
// review's case: run X records upload up-1 at T0, as run C goes on storing
// it until T0+5m and leaves its reservation; a resume at T0+1h takes C's in
// at its gate, and finds the upload completed, with X's record. X's record
// doesn't count what C stored after it, so the resume's reservation, which
// holds it, isn't released.
func TestBudgetHold_AnEarlierRecordDoesntSettleWhatAResumeTookIn(t *testing.T) {
	forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
		s.quota(t, 100)
		c, err := s.gate(t, "up-1", 60)
		require.NoError(t, err)
		require.NoError(t, c.Stored())
		s.record(t, "up-1", 10, "s3://b/p") // X's, as C goes on storing
		s.clock.add(5 * time.Minute)
		left, err := c.End()
		require.NoError(t, err)
		require.True(t, left)

		s.clock.add(time.Hour)
		m := s.manager(t)
		r, err := m.ReserveWindowBudgets("p", "up-1", volumeLoad(60))
		require.NoError(t, err, "10 recorded, and the resume's 60 with C's taken in")
		require.NotContains(t, s.held(t), c.ID(), "the resume took C's in")
		rec := m.UploadRecord("p", "up-1", "s3://b/p")
		require.True(t, rec.Found())
		assert.False(t, r.CountedByRecord(rec), "C stored after the record")
		left, err = r.End()
		require.NoError(t, err)
		assert.True(t, left, "left, holding what C stored")
		_, err = s.gate(t, "", 35)
		overVolume(t, err) // 10 recorded, C's 60 and 35 in
	})
}

// TestBudgetHold_AHoldSettledByAnEarlierRecordKeepsAReservationLeftAfterIt:
// the resume gates while C is still storing, so takes nothing in, and is
// settled by X's record an hour after C left. Its release, or its renewal,
// dropped C's reservation, by the time it was settled; C left it after
// X's record.
func TestBudgetHold_AHoldSettledByAnEarlierRecordKeepsAReservationLeftAfterIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, r *BudgetHold)
	}{
		{"its release", func(t *testing.T, r *BudgetHold) {
			left, err := r.End()
			require.NoError(t, err)
			require.False(t, left)
		}},
		{"its renewal", func(t *testing.T, r *BudgetHold) {
			require.NoError(t, r.renew())
			require.NoError(t, r.Release())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
				s.quota(t, 200)
				c, err := s.gate(t, "up-1", 60)
				require.NoError(t, err)
				require.NoError(t, c.Stored())
				s.record(t, "up-1", 10, "s3://b/p") // X's, at T0
				s.clock.add(time.Minute)
				m := s.manager(t)
				r, err := m.ReserveWindowBudgets("p", "up-1", volumeLoad(60))
				require.NoError(t, err, "C's is held, and counted")
				s.clock.add(4 * time.Minute)
				left, err := c.End()
				require.NoError(t, err)
				require.True(t, left)

				s.clock.add(time.Hour)
				assert.True(t, r.CountedByRecord(m.UploadRecord("p", "up-1", "s3://b/p")), "the resume took nothing in")
				tc.end(t, r)
				assert.Contains(t, s.held(t), c.ID(), "C left it after X's record")
				_, err = s.gate(t, "", 150)
				overVolume(t, err) // 10 recorded, C's 60 and 150 in
			})
		})
	}
}

// TestBudgetHold_ARecordBeforeARenewalTookAReservationInDoesntReleaseIt:
// run B records upload up-1, and C, a run of it beside B, leaves its
// reservation after the record; B's renewal takes it in before B is marked
// recorded. B's record doesn't count what C stored after it, so B's
// reservation, which holds it, isn't released. One C left before B's
// record is counted by it. #3044 review, round 4: on a local store too: B's
// renewal took it in, C's run having left it, before B's process recorded
// the upload, which that process's own clock orders. A record there is
// taken as made a day before its host's time, so it wasn't, erring high.
// Round 5: before B's run began its record (BudgetHold.Recording).
func TestBudgetHold_ARecordBeforeARenewalTookAReservationInDoesntReleaseIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		// leftBefore is whether C leaves before B's record.
		leftBefore bool
	}{
		{"C left after the record", false},
		{"C left before the record", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
				s.quota(t, 200)
				b, err := s.gate(t, "up-1", 60)
				require.NoError(t, err)
				require.NoError(t, b.Stored())
				c, err := s.gate(t, "up-1", 60)
				require.NoError(t, err)
				require.NoError(t, c.Stored())
				leave := func() {
					left, err := c.End()
					require.NoError(t, err)
					require.True(t, left)
					s.clock.add(time.Minute)
					require.NoError(t, b.renew(), "B's renewal takes C's in")
					require.NotContains(t, s.held(t), c.ID())
				}
				if tc.leftBefore {
					leave()
					s.clock.add(10 * time.Minute)
				}
				b.Recording()                              // round 5: B's run begins its record
				rec := s.record(t, "up-1", 60, "s3://b/p") // B's run's
				s.clock.add(2 * time.Minute)
				if !tc.leftBefore {
					leave()
				}
				settled := tc.leftBefore
				assert.Equal(t, settled, b.Recorded(rec))
				left, err := b.End()
				require.NoError(t, err)
				assert.Equal(t, !settled, left)
				_, err = s.gate(t, "", 100)
				if settled {
					require.NoError(t, err, "60 recorded and 100 in")
					return
				}
				overVolume(t, err) // 60 recorded, B's 60, with C's, and 100 in
			})
		})
	}
}

// TestBudgetHold_ASettledHoldLeavesAloneAReservationAtAnotherLocation: run
// Q of upload up-2 left its reservation at s3://b/q a day before run H of
// up-2, in the same project, recorded it at s3://b/p. H's record counts
// nothing at s3://b/q, so its hold's settle leaves Q's alone; one at
// s3://b/p it settles. A hold settled with no record that locates the
// upload settles nothing but its own reservation.
func TestBudgetHold_ASettledHoldLeavesAloneAReservationAtAnotherLocation(t *testing.T) {
	for _, tc := range []struct {
		name, at string
		record   bool
		dropped  bool
	}{
		{"at another location", "s3://b/q", true, false},
		{"at its location", "s3://b/p", true, true},
		{"by a record of no location", "s3://b/p", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachSettleStore(t, -26*time.Hour, func(t *testing.T, s settleStore) {
				s.quota(t, 200)
				q, err := s.gate(t, "up-2", 60)
				require.NoError(t, err)
				require.NoError(t, q.Stored())
				q.Unresumable(tc.at)
				h, err := s.gate(t, "up-2", 60)
				require.NoError(t, err, "Q's is held: H doesn't take it in")
				require.NoError(t, h.Stored())
				left, err := q.End()
				require.NoError(t, err)
				require.True(t, left)

				s.clock.add(26 * time.Hour)
				var rec UploadRecord
				if tc.record {
					rec = s.record(t, "up-2", 60, "s3://b/p")
				}
				assert.True(t, h.Recorded(rec))
				left, err = h.End()
				require.NoError(t, err)
				require.False(t, left)
				if tc.dropped {
					assert.NotContains(t, s.held(t), q.ID())
					return
				}
				assert.Contains(t, s.held(t), q.ID())
				if tc.record {
					_, err = s.gate(t, "", 100)
					overVolume(t, err) // 60 recorded, Q's 60 and 100 in
				}
			})
		})
	}
}

// TestSettledBy_ARecordIsDatedByTheStoresClock: whether a record settles a
// reservation its run left is judged by the store's clock, the record's
// StoreAt, where it has one, with a minute's slack; by its host's, taken as
// a day earlier, where it hasn't. A record that names no location settles
// nothing.
func TestSettledBy_ARecordIsDatedByTheStoresClock(t *testing.T) {
	left := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	r := budgetReservation{ID: "r", Holder: "h", Project: "p", UploadID: "up", Made: left.Add(-time.Hour), Left: left,
		Expires: left.Add(LeftReservationTTL), Stored: left.Add(-time.Hour)}
	for name, tc := range map[string]struct {
		start, storeAt time.Time
		location       string
		settled        bool
	}{
		"its host 20 minutes ahead, no store time":             {start: left.Add(20 * time.Minute), settled: false},
		"its host an hour ahead, the store's time before":      {start: left.Add(time.Hour), storeAt: left.Add(-30 * time.Second)},
		"its host an hour ahead, the store's 30 seconds after": {start: left.Add(time.Hour), storeAt: left.Add(30 * time.Second)},
		"its host behind, the store's 2 minutes after":         {start: left.Add(-time.Hour), storeAt: left.Add(2 * time.Minute), settled: true},
		"its host a day after, no store time":                  {start: left.Add(25 * time.Hour), settled: true},
		"its host a day after, at no location":                 {start: left.Add(25 * time.Hour), location: "-"},
	} {
		t.Run(name, func(t *testing.T) {
			store, _ := localTestStore(t)
			m := testManager(t, store, nil)
			location := "s3://b/p"
			if tc.location == "-" {
				location = ""
			}
			b := m.accrualBook()
			b.mu.Lock()
			b.view.Entries = []AccrualEntry{{ID: "e", Project: "p", UploadID: "up", Location: location, Origin: AccrualFromRecord,
				Start: tc.start, StoreAt: tc.storeAt}}
			b.mu.Unlock()
			assert.Equal(t, tc.settled, !r.settledBy(m.uploadRecords(), left.Add(30*time.Hour)).IsZero())
		})
	}
}

// TestRecordAccrual_DatesARecordByTheStoresClock: a record on an S3 store
// is dated by S3's clock, its Date header, here years from this host's, and
// keeps it as the store holds it; one on a local store, which has no clock
// of its own, isn't.
func TestRecordAccrual_DatesARecordByTheStoresClock(t *testing.T) {
	entryOf := func(t *testing.T, m *Manager) AccrualEntry {
		t.Helper()
		for _, e := range m.AccrualLedger().Entries {
			if e.UploadID == "up" {
				return e
			}
		}
		require.FailNow(t, "no entry of the upload")
		return AccrualEntry{}
	}
	t.Run("a local store", func(t *testing.T) {
		store, _ := localTestStore(t)
		m := testManager(t, store, nil)
		recordUploadAt(t, m, "p", "up", 1, "s3://b/p")
		assert.True(t, entryOf(t, m).StoreAt.IsZero())
	})
	t.Run("an S3 store", func(t *testing.T) {
		isolateBudgetStore(t)
		client := substrateS3At(t, storeTime)
		m := testManager(t, newS3Store(context.Background(), client, "accrual-test", "team/", nil), nil)
		recordUploadAt(t, m, "p", "up", 1, "s3://b/p")
		assert.WithinDuration(t, storeTime, entryOf(t, m).StoreAt, time.Minute)
		reread := testManager(t, newS3Store(context.Background(), client, "accrual-test", "team/", nil), nil)
		assert.WithinDuration(t, storeTime, entryOf(t, reread).StoreAt, time.Minute, "as the store holds it")
		assert.True(t, reread.UploadRecord("p", "up", "s3://b/p").Found())
		assert.False(t, reread.UploadRecord("q", "up", "s3://b/p").Found(), "another project's")
		assert.False(t, reread.UploadRecord("p", "up", "s3://b/q").Found(), "at another location")
	})
}
