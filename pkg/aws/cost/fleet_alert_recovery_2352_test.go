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

// TestFleetConditions_ARecoveryEndsTheirCooldown pins the #2352 review's
// item 4: the cooldowns of fleet monitor's failed-listing and
// failed-budget-check alerts were time-only, so a failure, a recovery, then
// a new failure within the cooldown period (24h by default) sent nothing for
// the new one. A recovery ends its own condition's cooldown, and no other's.
func TestFleetConditions_ARecoveryEndsTheirCooldown(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	srv, log := newAlertLog(t)
	mgr := staleWriterWebhookManager(t, srv.URL, time.Hour)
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
	budgetFailed()
	listFailed()
	require.Equal(t, 1, count(budget), "the cooldown holds back the second failed budget check")
	require.Equal(t, 1, count(listing), "and the second failed listing")

	mgr.BudgetCheckRecovered(target)
	budgetFailed()
	listFailed()
	assert.Equal(t, 2, count(budget), "a budget check that fails after one that worked alerts at once")
	assert.Equal(t, 1, count(listing), "a budget check that worked doesn't end the failed listing's cooldown")

	mgr.FleetListRecovered(target)
	listFailed()
	budgetFailed()
	assert.Equal(t, 2, count(listing), "a listing that fails after one that worked alerts at once")
	assert.Equal(t, 2, count(budget), "a listing that worked doesn't end the failed budget check's cooldown")

	mgr.FleetListRecovered("s3://b/other")
	listFailed()
	assert.Equal(t, 2, count(listing), "another fleet's recovery ends only its own cooldown")

	// A recovery with nothing held, and on a manager that never sent, is a no-op.
	mgr.BudgetCheckRecovered("s3://b/never")
	(&Manager{}).BudgetCheckRecovered(target)
}

// TestAlertCooldowns_ClearIsSavedToTheFile: a cleared cooldown is removed
// from the cooldown file too, so the next process (a cron `fleet monitor
// --once`) doesn't hold the alert back. A clear that finds nothing doesn't
// rewrite the file.
func TestAlertCooldowns_ClearIsSavedToTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), alertCooldownsFile)
	k := cooldownKey{scope: "fleet:s3://b/nas", kind: AlertTypeStaleWriter, condition: conditionBudgetCheckFailed, channel: "webhook"}
	other := k
	other.condition = conditionFleetListFailed

	c := newAlertCooldowns()
	c.keepIn(path, nil)
	for _, key := range []cooldownKey{k, other} {
		require.Empty(t, c.reserve(key, time.Hour))
		c.delivered(key, time.Hour)
	}
	held := func(key cooldownKey) bool {
		t.Helper()
		next := newAlertCooldowns()
		next.keepIn(path, nil)
		why := next.reserve(key, time.Hour)
		next.release(key)
		return why != ""
	}
	require.True(t, held(k), "a new process is held by the delivery")

	c.clear(k.scope, k.kind, k.condition)
	assert.False(t, held(k), "a new process isn't held once it is cleared")
	assert.True(t, held(other), "another condition stays held")
	assert.Empty(t, c.reserve(k, time.Hour), "nor is this one")
	c.release(k)
}
