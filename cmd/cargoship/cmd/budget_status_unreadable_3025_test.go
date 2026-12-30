package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #3025: with the budget gate's reservations unreadable, every gate a cost
// budget or volume quota applies to refuses, yet `budget status` said
// "Status: ✅ OK" and exited 0, its --json had nothing to show it, and the
// only word was a line on stderr. It now says so in both, the status isn't
// OK, and it exits 1, as a command that ran and failed does.

// requireStatusUnjudged runs `budget status` of args on store, whose
// reservations, at where, can't be read, and checks that the text and the
// JSON say so, that neither says OK, and that each exits 1.
func requireStatusUnjudged(t *testing.T, store, where string, args ...string) {
	t.Helper()
	stdout := requireStatusUnjudgedHeader(t, store, where, args...)
	assert.Contains(t, stdout, "Status:            ⚠️  UNKNOWN: the budget gate's reservations can't be read", "%v", args)
}

// requireStatusUnjudgedHeader is requireStatusUnjudged, but for a project
// with no limit of its own, which a global limit applies to (#3051
// review): it has no Status line to say UNKNOWN. It returns the text.
func requireStatusUnjudgedHeader(t *testing.T, store, where string, args ...string) string {
	t.Helper()
	cmd := append(append([]string{"budget", "status"}, args...), "--store", store)
	stdout, stderr, err := runSplit(t, cmd...)
	require.Error(t, err, "the budget can't be judged:\n%s", stdout)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "the budget gate's reservations can't be read, so the budget can't be judged", stderr)
	assert.NotContains(t, stdout, "✅ OK", "%v: no status is OK", args)
	assert.Contains(t, stdout, "⚠️  RESERVATIONS UNREADABLE: the budget gate's reservations can't be read, so this budget can't be "+
		"judged, and every upload a cost budget or volume quota applies to is refused until they can be: ", "%v", args)
	assert.Contains(t, stdout, where, "%v: it names the file", args)
	text := stdout

	stdout, stderr, err = runSplit(t, append(cmd, "--json")...)
	require.Error(t, err, "the budget can't be judged:\n%s", stdout)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &doc), "stdout is still the status, one JSON document:\n%s\n%s", stdout, stderr)
	why, _ := doc["reservations_unreadable"].(string)
	assert.Contains(t, why, where, "%v --json: it names the file", args)
	assert.NotContains(t, doc, "reservations")
	return text
}

func TestBudgetStatus_UnreadableReservationsAreNotOK(t *testing.T) {
	for name, set := range map[string]cost.BudgetLimitsUpdate{
		"a cost budget":  {MaxBudget: new(5.0)},
		"a volume quota": {MaxVolumeGB: new(100.0)}, // #2947: it reserves too
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			store := filepath.Join(t.TempDir(), "budgets.json")
			_, err := gateManager(t, store).UpdateProjectBudget("a", set)
			require.NoError(t, err)
			_, err = gateManager(t, store).UpdateGlobalBudget(set)
			require.NoError(t, err)
			where := filepath.Join(filepath.Dir(store), "budgets.reservations.json")
			require.NoError(t, os.WriteFile(where, []byte("{not json"), 0o600))

			// Every gate refuses.
			_, err = enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1",
				budgetLoad{sizeGB: 1, objects: 1})
			var unenforceable *cost.BudgetUnenforceableError
			require.True(t, errors.As(err, &unenforceable), "the gate refuses: %v", err)

			// Named as the error quotes it: on Windows, with its
			// backslashes escaped.
			requireStatusUnjudged(t, store, strconv.Quote(where), "a")
			requireStatusUnjudged(t, store, strconv.Quote(where), "--global")
		})
	}
}

// One reservation that can't be counted is listed, with why, as before,
// and every gate refuses while it is counted: so the status isn't OK
// either. The command read them all, so it exits 0.
func TestBudgetStatus_AReservationThatCantBeCountedIsNotOK(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := filepath.Join(t.TempDir(), "budgets.json")
	_, err := gateManager(t, store).UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: new(5.0), MaxVolumeGB: new(100.0)})
	require.NoError(t, err)
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1",
		budgetLoad{sizeGB: 1, objects: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = hold.Release() }) // it can't count its own any more
	file := filepath.Join(filepath.Dir(store), "budgets.reservations.json")
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	doc["reservations"].([]any)[0].(map[string]any)["loads"].([]any)[0].([]any)[0].(map[string]any)["bytes"] = -1
	data, err = json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, data, 0o600))

	stdout, stderr, err := runSplit(t, "budget", "status", "a", "--store", store)
	require.NoError(t, err, stderr)
	assert.NotContains(t, stdout, "✅ OK")
	const unknown = "  Status:            ⚠️  UNKNOWN: one of the budget gate's reservations can't be counted, so every upload " +
		"it applies to is refused (below)\n"
	assert.Equal(t, 2, strings.Count(stdout, unknown), "the cost budget's and the volume quota's:\n%s", stdout)
	assert.Contains(t, stdout, "can't be counted, so every gate refuses until ")
}
