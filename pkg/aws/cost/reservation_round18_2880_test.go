package cost

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 18: settle let go of writing between deciding to
// write a settled hold's reservation and writing it. An End, or a Release,
// in that gap ended the hold and released it, or failed to; settle's
// renewal then skipped the ended hold, so wrote nothing and failed
// nothing. A release that failed there said the plain "other gates count
// it until", with no `budget release`, while the store kept the
// reservation 7 days for data a record counts. Now settle holds writing
// through its write, which End and Release wait for.

// failedReleases is a local store whose reservation writes fail when they
// drop the reservation id names: its release.
type failedReleases struct {
	localStore
	id *idOnce
}

// idOnce is an id set once, read by the store's writes.
type idOnce struct {
	mu sync.Mutex
	id string
}

func (o *idOnce) set(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.id = id
}

func (o *idOnce) get() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.id
}

func (s failedReleases) reservationStore() reservationStore {
	return failedReleaseWrites{reservationStore: s.localStore.reservationStore(), id: s.id}
}

type failedReleaseWrites struct {
	reservationStore
	id *idOnce
}

func (w failedReleaseWrites) saveReservations(ctx context.Context, d reservationDoc, tok Token) error {
	if id := w.id.get(); id != "" && !slices.ContainsFunc(d.Reservations, func(r budgetReservation) bool { return r.ID == id }) {
		return errors.New("injected release failure")
	}
	return w.reservationStore.saveReservations(ctx, d, tok)
}

func TestBudgetHold_AnEndBetweenSettlesDecisionAndItsWriteWaitsForIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(h *BudgetHold) error
	}{
		{"End", func(h *BudgetHold) error {
			left, err := h.End()
			if left {
				return errors.New("left, not released")
			}
			return err
		}},
		{"Release", func(h *BudgetHold) error { return h.Release() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := reservedLifetimeBudget(t, 10)
			clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
			ids := &idOnce{}
			h, err := clockedManager(t, failedReleases{localStore: base, id: ids}, clock).ReserveWindowBudgets("p", "", smallLoad)
			require.NoError(t, err)
			storing(t, h, "up-1")
			clock.add(time.Minute)
			require.NoError(t, h.renew())
			kept := storedReservations(t, base)[0].Keep
			require.False(t, kept.IsZero(), "storing, it is kept 7 days for its data")
			ids.set(h.ID()) // its release fails from now on

			ended := make(chan error, 1)
			h.g.settling = func() {
				h.g.settling = nil
				go func() { ended <- tc.end(h) }()
				select {
				case err := <-ended: // it ended h between the two
					ended <- err
				case <-time.After(time.Second): // it waits for the write
				}
			}
			h.Recorded(UploadRecord{})
			err = <-ended
			require.Error(t, err, "its release failed")
			rs := storedReservations(t, base)
			require.Len(t, rs, 1)
			if !rs[0].Keep.IsZero() {
				assert.Contains(t, err.Error(), ReleaseCommand(h.ID()),
					"the store keeps it 7 days, so the error names what removes it")
			}
			assert.True(t, rs[0].Keep.IsZero(), "settle's write landed first: not kept for data a record counts: %s", rs[0].Keep)
			assert.Contains(t, err.Error(), "other gates count it until "+h.Expires().UTC().Format(time.RFC3339), "until its expiry")
			assert.NotContains(t, err.Error(), kept.UTC().Format(time.RFC3339), "not 7 days on")
			assert.NotContains(t, err.Error(), "no record counts")
			ids.set("")
			assertLapses(t, base, clock) // and should its process then die
		})
	}
}
