package cost

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// TestManager_BudgetOverrunsHoldTheirBookings pins #2122: a window that
// BudgetOverruns judges for a booking holds that booking. It totalled the
// window to the book's clock, over [its start, now), as `budget status`
// does, so an early deletion booked at now wasn't in it: a read in the
// instant of the deletion, as one right after it gets on a clock that moves
// in steps (Windows'), judged the window without the charge it was judging,
// and an overrun the deletion caused went unreported. A read after the
// clock stepped back was the same. Requests booked as an entry opens (a
// balance's new chunk) were too. Each row judges both the project's budget
// and the global one, each with a limit the booking alone takes the window
// over.
func TestManager_BudgetOverrunsHoldTheirBookings(t *testing.T) {
	for _, tc := range []struct {
		name string
		// moved is where the clock is when the overruns are judged, from
		// where it was when the booking was made.
		moved time.Duration
	}{
		{"read at the booking's instant", 0},
		{"read after the clock stepped back a second", -time.Second},
	} {
		t.Run("early deletion, "+tc.name, func(t *testing.T) {
			start := overrunsAt.AddDate(0, 0, -10)
			e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			e.Start, e.AccrueFrom = start, start
			store, _ := localTestStore(t)
			seedAccrual(t, store, e)
			m := testManager(t, store, nil)
			tick := pinAccrualClock(t, m, overrunsAt)
			require.NoError(t, m.SetProjectBudget("p", 1000, 0, 0, 0))
			require.NoError(t, m.SetGlobalBudget(1000, 0, 0, 0))
			was := windowAccrued(t, m, "p")

			tick()
			rep, err := m.RecordDeletion(context.Background(), wholeDeletion("up-a"))
			require.NoError(t, err)
			require.Len(t, rep.Closed, 1)
			early := rep.Closed[0].EarlyDeletion
			require.Positive(t, early.NetCost, "within GLACIER_IR's 90 days")
			b := []Booking{{Project: "p", At: rep.At, Amount: early}}

			limit := was.NetCost + early.NetCost/2
			require.NoError(t, m.SetProjectBudget("p", limit, 0, 0, 0))
			require.NoError(t, m.SetGlobalBudget(limit, 0, 0, 0))
			pinAccrualClock(t, m, rep.At.Add(tc.moved))
			got := m.BudgetOverruns(b)
			require.Len(t, got, 2, "the project's budget and the global one")
			for _, o := range got {
				assert.True(t, o.Crossed, "%q: the booking took it over", o.Project)
				assert.Equal(t, early, o.Booked)
				assert.InDelta(t, was.NetCost+early.NetCost, o.Accrued.NetCost, 1e-6, "%q: the window holds the booking", o.Project)
			}
		})
	}

	t.Run("requests booked as an entry opens, read at that instant", func(t *testing.T) {
		e := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1000)
		e.Start, e.AccrueFrom = overrunsAt, overrunsAt
		e.OneTime = pricelist.NewAmount(0.005, 0.004)
		store, _ := localTestStore(t)
		seedAccrual(t, store, e)
		m := testManager(t, store, nil)
		pinAccrualClock(t, m, overrunsAt)
		limit := e.OneTime.NetCost / 2
		require.NoError(t, m.SetProjectBudget("p", limit, 0, 0, 0))
		require.NoError(t, m.SetGlobalBudget(limit, 0, 0, 0))
		got := m.BudgetOverruns([]Booking{{Project: "p", At: overrunsAt, Amount: e.OneTime}})
		require.Len(t, got, 2, "the project's budget and the global one")
		for _, o := range got {
			assert.True(t, o.Crossed, "%q: the requests took it over", o.Project)
			assert.InDelta(t, e.OneTime.NetCost, o.Accrued.NetCost, 1e-9, "%q: the window holds the requests", o.Project)
		}
	})
}

// TestManager_BudgetOverrunsJudgeNoWindowThatEnded: #2122 doesn't change
// that a deletion just before its budget's window ended, judged once the
// next one began, isn't judged: its early deletion is in the window that
// ended, and a window that has ended isn't (#1941 review r3).
func TestManager_BudgetOverrunsJudgeNoWindowThatEnded(t *testing.T) {
	at := time.Date(2027, 1, 31, 23, 59, 58, 5e8, time.UTC)
	start := at.AddDate(0, 0, -10)
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	e.Start, e.AccrueFrom = start, start
	store, _ := localTestStore(t)
	seedAccrual(t, store, e)
	m := testManager(t, store, nil)
	tick := pinAccrualClock(t, m, at)
	tiny := 0.000001
	require.NoError(t, m.SetProjectBudget("p", tiny, 0, 0, 0))
	require.NoError(t, m.SetGlobalBudget(tiny, 0, 0, 0))

	tick() // 23:59:59.5 on 31 January
	rep, err := m.RecordDeletion(context.Background(), wholeDeletion("up-a"))
	require.NoError(t, err)
	require.Len(t, rep.Closed, 1)
	b := []Booking{{Project: "p", At: rep.At, Amount: rep.Closed[0].EarlyDeletion}}
	require.Positive(t, b[0].Amount.NetCost)

	tick() // 00:00:00.5 on 1 February
	assert.Empty(t, m.BudgetOverruns(b), "booked in January's window, judged in February's")
}
