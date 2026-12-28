package cost

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 6: a leave whose write failed said its reservation
// stayed seven days, where the store held it as a held one lapsing within
// 15 minutes, and a renewal whose write failed moved the expiry it gave on;
// a resume's gate on another host replaced the held reservation of a run of
// its upload still going there, which then went uncounted until its next
// renewal; and an S3 store whose credentials' s3:ListBucket doesn't cover
// the reservations' object refused every gate, as S3 answers the read of
// an object that doesn't exist with 403 to them, not 404.

func TestBudgetHold_AFailedWriteSaysTheExpiryTheStoreHolds(t *testing.T) {
	setUp := func(t *testing.T) (localStore, *atomic.Bool, *pinnedClock, *BudgetHold) {
		t.Helper()
		var fail atomic.Bool
		base := reservedLifetimeBudget(t, 15)
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		m := clockedManagers(t, flakyReservations{localStore: base, fail: &fail}, clock, 1)[0]
		h, err := m.ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err)
		storing(t, h, "up-1")
		require.True(t, h.Expires().Equal(clock.now().Add(ReservationTTL)))
		return base, &fail, clock, h
	}
	t.Run("a leave", func(t *testing.T) {
		base, fail, clock, h := setUp(t)
		held := h.Expires()
		// Round 15: the store holds it kept for its stored data, from the
		// write of its mark, and the leave would have moved that on.
		kept := h.CountedUntil()
		require.True(t, kept.Equal(clock.now().Add(LeftReservationTTL)), "kept as long as a left one is (Keep)")
		clock.add(time.Minute)
		fail.Store(true)
		left, err := h.End()
		fail.Store(false)
		assert.True(t, left)
		require.Error(t, err)
		assert.True(t, h.Expires().Equal(held), "the store still holds it held: %s, not %s", h.Expires(), held)
		assert.True(t, h.CountedUntil().Equal(kept), "and kept as its mark's write left it")
		assert.Contains(t, err.Error(), "other gates count it until "+kept.UTC().Format(time.RFC3339))
		assert.NotContains(t, err.Error(), clock.now().Add(LeftReservationTTL).UTC().Format(time.RFC3339))
		rs := storedReservations(t, base)
		require.Len(t, rs, 1)
		assert.True(t, rs[0].Left.IsZero() && rs[0].Expires.Equal(held) && rs[0].Keep.Equal(kept), "as the store says")
	})
	t.Run("a leave that is written", func(t *testing.T) {
		_, _, clock, h := setUp(t)
		left, err := h.End()
		require.NoError(t, err)
		assert.True(t, left)
		assert.True(t, h.Expires().Equal(clock.now().Add(LeftReservationTTL)), "a left reservation lasts LeftReservationTTL")
	})
	t.Run("a renewal", func(t *testing.T) {
		base, fail, clock, h := setUp(t)
		held := h.Expires()
		clock.add(reservationRenewEvery)
		fail.Store(true)
		require.Error(t, h.renew())
		fail.Store(false)
		assert.True(t, h.Expires().Equal(held), "the store still holds the expiry before it: %s, not %s", h.Expires(), held)
		assert.True(t, h.g.expires().Equal(held), "and the renewal's warning says it")
		require.NoError(t, h.renew())
		assert.True(t, h.Expires().Equal(clock.now().Add(ReservationTTL)), "one written moves it on")
		assert.True(t, storedReservations(t, base)[0].Expires.Equal(h.Expires()))
		require.NoError(t, h.Release())
	})
}

func TestReserveWindowBudgets_AResumeCountsALiveRunOfItsUpload(t *testing.T) {
	t.Run("another host's run", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		ms := clockedManagers(t, store, clock, 2)
		running, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
		require.NoError(t, err)
		storing(t, running, "up-1") // host A's run of up-1 is storing it

		_, err = ms[1].ReserveWindowBudgets("p", "up-1", bigLoad)
		var over *BudgetExceededError
		require.ErrorAs(t, err, &over, "a resume of up-1 on host B counts the run still going")
		assert.Equal(t, []string{running.res.ID}, reservationsIn(t, store), "and leaves its reservation")

		running.abandon() // the run died: its reservation lapses
		clock.add(ReservationTTL + time.Second)
		resumed, err := ms[1].ReserveWindowBudgets("p", "up-1", bigLoad)
		require.NoError(t, err, "once it lapses, the resume passes")
		assert.Equal(t, []string{resumed.res.ID}, reservationsIn(t, store))
		require.NoError(t, resumed.Release())
	})
	t.Run("a run that left it", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		ms := clockedManagers(t, store, &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}, 2)
		stopped, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
		require.NoError(t, err)
		storing(t, stopped, "up-1")
		left, err := stopped.End()
		require.NoError(t, err)
		require.True(t, left)
		resumed, err := ms[1].ReserveWindowBudgets("p", "up-1", bigLoad)
		require.NoError(t, err, "a left one is replaced")
		assert.Equal(t, []string{resumed.res.ID}, reservationsIn(t, store))
		assert.False(t, resumed.res.Stored.IsZero(), "and what its run stored is the resume's to count")
		require.NoError(t, resumed.Release())
	})
	t.Run("its own Manager's", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		m := testManager(t, store, &bytes.Buffer{})
		first, err := m.ReserveWindowBudgets("p", "up-1", bigLoad)
		require.NoError(t, err)
		first.abandon() // its End failed
		again, err := m.ReserveWindowBudgets("p", "up-1", bigLoad)
		require.NoError(t, err, "one its own Manager held is replaced")
		assert.Equal(t, []string{again.res.ID}, reservationsIn(t, store))
		require.NoError(t, again.Release())
	})
}

// listlessS3 is an s3API whose credentials' s3:ListBucket doesn't cover the
// budget gate's reservations, as one conditioned on s3:prefix doesn't: S3
// answers their read, while they don't exist, with 403, not 404. The
// ledger's objects are read as fakeS3 reads them, as in a store whose
// projects fill every shard. put denies their PUT too, and get their read
// once they exist.
type listlessS3 struct {
	*fakeS3
	get, put bool
}

func (l listlessS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if key := aws.ToString(in.Key); strings.HasSuffix(key, reservationsName) {
		l.mu.Lock()
		_, exists := l.objects[key]
		l.mu.Unlock()
		if !exists || l.get {
			return nil, accessDenied()
		}
	}
	return l.fakeS3.GetObject(ctx, in, opts...)
}

func (l listlessS3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if l.put && strings.HasSuffix(aws.ToString(in.Key), reservationsName) {
		return nil, accessDenied()
	}
	return l.fakeS3.PutObject(ctx, in, opts...)
}

func TestReserveWindowBudgets_ListBucketThatDoesntCoverTheReservations(t *testing.T) {
	isolateBudgetStore(t)
	const key = ".cargoship/accrual/v1/reservations.json"
	budget := func(t *testing.T) *fakeS3 {
		t.Helper()
		f := newFakeS3()
		set := testManager(t, newTestS3Store(f), nil)
		require.NoError(t, set.SetProjectBudget("p", 10, 0, 0.8, 0.8))
		_, err := set.UpdateProjectBudget("p", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
		require.NoError(t, err)
		return f
	}
	gate := func(t *testing.T, client s3API) (*BudgetHold, error) {
		t.Helper()
		return testManager(t, newS3Store(context.Background(), client, "test-bucket", ".cargoship/", nil), nil).
			ReserveWindowBudgets("p", "", bigLoad)
	}
	t.Run("the gate creates them", func(t *testing.T) {
		f := budget(t)
		h, err := gate(t, listlessS3{fakeS3: f})
		require.NoError(t, err, "the 403 of an object that may not exist is answered by creating it")
		f.mu.Lock()
		_, ok := f.objects[key]
		f.mu.Unlock()
		require.True(t, ok)
		_, err = gate(t, listlessS3{fakeS3: f})
		var over *BudgetExceededError
		require.ErrorAs(t, err, &over, "a second gate counts the first's")
		require.NoError(t, h.Release())
		h, err = gate(t, listlessS3{fakeS3: f})
		require.NoError(t, err)
		require.NoError(t, h.Release())
	})
	t.Run("a command that only reads them writes nothing", func(t *testing.T) {
		f := budget(t)
		m := testManager(t, newS3Store(context.Background(), listlessS3{fakeS3: f}, "test-bucket", ".cargoship/", nil), nil)
		_, err := m.GateReservations("p", false)
		require.ErrorIs(t, err, errAccrualAccessDenied)
		assert.Contains(t, err.Error(), "s3:ListBucket")
		f.mu.Lock()
		_, ok := f.objects[key]
		f.mu.Unlock()
		assert.False(t, ok, "`budget status` creates nothing")
	})
	for name, tc := range map[string]struct {
		client func(*fakeS3) s3API
		exists bool
		want   []string
	}{
		"nor may they create them": {
			client: func(f *fakeS3) s3API { return listlessS3{fakeS3: f, put: true} },
			want:   []string{"s3:ListBucket", "s3:GetObject", "s3:PutObject", "arn:aws:s3:::test-bucket"},
		},
		"they exist, and may not be read": {
			client: func(f *fakeS3) s3API { return listlessS3{fakeS3: f, get: true} },
			exists: true,
			want:   []string{"s3:ListBucket", "s3:GetObject", "arn:aws:s3:::test-bucket"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := budget(t)
			if tc.exists {
				data, err := encodeReservationDoc(reservationDoc{})
				require.NoError(t, err)
				f.mu.Lock()
				f.objects[key], f.etags[key] = data, `"r"`
				f.mu.Unlock()
			}
			h, err := gate(t, tc.client(f))
			assert.Nil(t, h)
			var ue *BudgetUnenforceableError
			require.ErrorAs(t, err, &ue)
			assert.True(t, errors.Is(err, errAccrualAccessDenied), "%v", err)
			for _, want := range tc.want {
				assert.Contains(t, err.Error(), want)
			}
			f.mu.Lock()
			data, ok := f.objects[key]
			etag := f.etags[key]
			f.mu.Unlock()
			if tc.exists {
				assert.Equal(t, `"r"`, etag, "what is there is left as it was")
			} else {
				assert.False(t, ok, "nothing is written: %s", data)
			}
		})
	}
}
