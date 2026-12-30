package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #3051 review: with the budget gate's reservations unreadable, a status
// that no limit applies to has nothing to judge, and no upload is refused
// for it, yet `budget status` said it can't be judged and exited 1. It now
// warns that they can't be read, and exits 0: for a project, when neither
// its own limits nor the global ones apply to it; for --global, when no
// global limit is set.

// requireStatusWarnsOnly runs `budget status` of args on store, whose
// reservations, at where, can't be read, and which no limit of the status
// applies to: each run warns, on stderr, that they can't be read, names
// where, and exits 0; the text has no UNREADABLE header, no UNKNOWN status,
// and the JSON still says why as reservations_unreadable.
func requireStatusWarnsOnly(t *testing.T, store, where string, args ...string) {
	t.Helper()
	cmd := append(append([]string{"budget", "status"}, args...), "--store", store)
	stdout, stderr, err := runSplit(t, cmd...)
	require.NoError(t, err, "%v: no limit applies, so there is nothing to judge:\n%s\n%s", args, stdout, stderr)
	assert.NotContains(t, stdout, "RESERVATIONS UNREADABLE", "%v", args)
	assert.NotContains(t, stdout, "UNKNOWN", "%v", args)
	assert.Contains(t, stderr, "⚠️  the budget gate's reservations can't be read, but no ", "%v", args)
	assert.Contains(t, stderr, where, "%v: it names the file", args)

	stdout, stderr, err = runSplit(t, append(cmd, "--json")...)
	require.NoError(t, err, "%v --json:\n%s\n%s", args, stdout, stderr)
	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &doc), "stdout is one JSON document:\n%s\n%s", stdout, stderr)
	why, _ := doc["reservations_unreadable"].(string)
	assert.Contains(t, why, where, "%v --json: it still says why", args)
	assert.Contains(t, stderr, "⚠️  the budget gate's reservations can't be read, but no ", "%v --json", args)
}

func TestBudgetStatus_UnreadableReservationsWithNoLimitWarnAndExit0(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := filepath.Join(t.TempDir(), "budgets.json")
	_, err := gateManager(t, store).UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: new(5.0)})
	require.NoError(t, err)
	// b's budget is unlimited: set, with neither limit.
	_, err = gateManager(t, store).UpdateProjectBudget("b", cost.BudgetLimitsUpdate{MaxBudget: new(0.0), MaxVolumeGB: new(0.0)})
	require.NoError(t, err)
	where := filepath.Join(filepath.Dir(store), "budgets.reservations.json")
	require.NoError(t, os.WriteFile(where, []byte("{not json"), 0o600))
	quoted := strconv.Quote(where) // as the error quotes it: on Windows, with its backslashes escaped

	// b has no limit, nor has the global budget: nothing to judge.
	requireStatusWarnsOnly(t, store, quoted, "b")
	requireStatusWarnsOnly(t, store, quoted, "--global")
	// a's cost budget applies to a.
	requireStatusUnjudged(t, store, quoted, "a")

	// A global limit applies to b too, and is one --global judges.
	for name, set := range map[string]cost.BudgetLimitsUpdate{
		"a global cost budget":    {MaxBudget: new(5.0)},
		"a global volume ceiling": {MaxVolumeGB: new(100.0)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := gateManager(t, store).UpdateGlobalBudget(set)
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := gateManager(t, store).UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: new(0.0), MaxVolumeGB: new(0.0)})
				require.NoError(t, err)
			})
			requireStatusUnjudgedHeader(t, store, quoted, "b") // b has no Status line of its own
			requireStatusUnjudged(t, store, quoted, "--global")
		})
	}
}
