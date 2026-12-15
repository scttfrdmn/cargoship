package cost

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
)

// TestFleetConditions_ARecoveryShortensTheirCooldown pins the #2352 review's
// item 4: the cooldowns of fleet monitor's failed-listing and
// failed-budget-check alerts were time-only, so a failure, a recovery, then
// a new failure within the cooldown period (24h here, the default) sent
// nothing for the new one. A recovery cuts its own condition's cooldown,
// and no other's, to fleetRecoveryCooldown from its last alert, so the new
// failure alerts within the hour, and one that flaps alerts at most hourly:
// a recovery that ended the cooldown sent one on every failure.
func TestFleetConditions_ARecoveryShortensTheirCooldown(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	srv, log := newAlertLog(t)
	mgr := staleWriterWebhookManager(t, srv.URL, 24*time.Hour)
	t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	clock := t0
	mgr.notifier.cooldowns.now = func() time.Time { return clock }
	at := func(d time.Duration) { clock = t0.Add(d) }
	ctx := context.Background()
	const target = "s3://b/nas"
	count := func(what string) int {
		log.mu.Lock()
		defer log.mu.Unlock()
		n := 0
		for _, a := range log.alerts {
			if strings.Contains(a.Description, what) {
				n++
			}
		}
		return n
	}
	const budget, listing = "could not check the budgets", "could not list the writers"
	budgetFailed := func() {
		require.NoError(t, mgr.NotifyBudgetCheckFailed(ctx, target, errors.New("parse budgets.json"), time.Hour))
	}
	listFailed := func() { require.NoError(t, mgr.NotifyFleetListFailed(ctx, target, errors.New("throttled"), time.Hour)) }

	budgetFailed()
	listFailed()
	require.Equal(t, 1, count(budget))
	require.Equal(t, 1, count(listing))

	// The budget check flaps on 5-minute passes for most of an hour.
	for m := 5 * time.Minute; m+5*time.Minute < time.Hour; m += 10 * time.Minute {
		at(m)
		mgr.BudgetCheckRecovered(target)
		at(m + 5*time.Minute)
		budgetFailed()
	}
	assert.Equal(t, 1, count(budget), "a check that fails again within the hour of its alert is held back")

	at(time.Hour + time.Minute)
	budgetFailed()
	listFailed()
	assert.Equal(t, 2, count(budget), "after the hour, a failure that followed a recovery alerts")
	assert.Equal(t, 1, count(listing), "with no recovery, the failed listing keeps the whole cooldown period")

	at(time.Hour + 5*time.Minute)
	mgr.BudgetCheckRecovered(target)
	at(time.Hour + 10*time.Minute)
	budgetFailed()
	assert.Equal(t, 2, count(budget), "the hour runs from the last alert")

	// A listing that recovers more than an hour after its alert: the next
	// failure alerts at once. Another fleet's recovery shortens nothing.
	mgr.FleetListRecovered(target)
	listFailed()
	assert.Equal(t, 2, count(listing), "a listing that fails an hour or more after its alert, past a recovery, alerts")
	assert.Equal(t, 2, count(budget), "a listing that worked doesn't shorten the failed budget check's cooldown")
	mgr.FleetListRecovered("s3://b/other")
	at(3 * time.Hour)
	listFailed()
	assert.Equal(t, 2, count(listing), "another fleet's recovery shortens only its own cooldown")

	// A recovery with nothing held, and on a manager that never sent, is a no-op.
	mgr.BudgetCheckRecovered("s3://b/never")
	(&Manager{}).BudgetCheckRecovered(target)
}

// TestAlertCooldowns_ShortenIsSavedToTheFile: a shortened cooldown is saved
// to the cooldown file, so the next process (a cron `fleet monitor --once`)
// is held back only as long.
func TestAlertCooldowns_ShortenIsSavedToTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), alertCooldownsFile)
	k := cooldownKey{scope: "fleet:s3://b/nas", kind: AlertTypeStaleWriter, condition: conditionBudgetCheckFailed, channel: "webhook"}
	other := k
	other.condition = conditionFleetListFailed
	t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

	c := newAlertCooldowns()
	c.now = func() time.Time { return t0 }
	c.keepIn(path, nil)
	for _, key := range []cooldownKey{k, other} {
		require.Empty(t, c.reserve(key, 24*time.Hour))
		c.delivered(key, 24*time.Hour)
	}
	heldAt := func(key cooldownKey, d time.Duration) bool {
		t.Helper()
		next := newAlertCooldowns()
		next.now = func() time.Time { return t0.Add(d) }
		next.keepIn(path, nil)
		why := next.reserve(key, 24*time.Hour)
		next.release(key)
		return why != ""
	}
	require.True(t, heldAt(k, 2*time.Hour), "a new process is held by the delivery")

	c.shorten(k.scope, k.kind, k.condition, time.Hour)
	assert.True(t, heldAt(k, 30*time.Minute), "a new process is held for the hour")
	assert.False(t, heldAt(k, time.Hour+time.Minute), "and not after it")
	assert.True(t, heldAt(other, time.Hour+time.Minute), "another condition keeps its cooldown")
	c.shorten(k.scope, k.kind, k.condition, 2*time.Hour)
	assert.False(t, heldAt(k, time.Hour+time.Minute), "a shorten never lengthens one")
}
