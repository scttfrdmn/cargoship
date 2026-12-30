package cmd

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #3014: `budget status PROJECT` printed "Reserved: N by the budget gate"
// in its cost budget section for a project with no cost budget. Since
// #2947 a volume quota reserves too, so the reservations are listed under
// each limit that counts them: the cost budget's section when the project
// has one, else the volume quota's, and else a section of their own that
// says which budget counts them, if any does. `budget status --global`
// does the same for the global budget and volume ceiling.

// reservedStatus is the text of `budget status args` on store, cut into
// its cost budget section, its volume section, and what follows them.
func reservedStatus(t *testing.T, store string, args ...string) (costPart, volumePart, rest string) {
	t.Helper()
	stdout, stderr, err := runSplit(t, append(append([]string{"budget", "status"}, args...), "--store", store)...)
	require.NoError(t, err, stderr)
	costAt := strings.Index(stdout, "=== Cost Budget ===")
	volumeAt := strings.Index(stdout, "=== Volume")
	require.True(t, costAt >= 0 && volumeAt > costAt, stdout)
	costPart, volumePart = stdout[costAt:volumeAt], stdout[volumeAt:]
	if at := strings.Index(volumePart, "=== Budget Gate Reservations ==="); at >= 0 {
		volumePart, rest = volumePart[:at], volumePart[at:]
	}
	return costPart, volumePart, rest
}

// holdFor makes a reservation of upload-1 for project on store, which
// another gate holds, in flight, until the test ends.
func holdFor(t *testing.T, store, project string) {
	t.Helper()
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), project, "STANDARD", "us-east-1",
		budgetLoad{sizeGB: 1, objects: 1})
	require.NoError(t, err)
	require.NotNil(t, hold, "a cost budget or a volume quota reserves")
	t.Cleanup(func() { _ = hold.Release() })
	nameBudgetHold(io.Discard, hold, "upload-1")
}

func TestBudgetStatus_ListsTheReservationsUnderTheLimitsThatCountThem(t *testing.T) {
	const inFlight = "    upload upload-1: in flight on "
	const costLine = "  Reserved:          1 by the budget gate, counted until their records count them\n"
	const volumeLine = "  Reserved:          1.00 GB, by 1 of the budget gate's reservations"
	newStore := func(t *testing.T, project, global cost.BudgetLimitsUpdate) string {
		t.Helper()
		t.Setenv("HOME", t.TempDir())
		store := filepath.Join(t.TempDir(), "budgets.json")
		_, err := gateManager(t, store).UpdateProjectBudget("p", project)
		require.NoError(t, err)
		if global.MaxBudget != nil || global.MaxVolumeGB != nil {
			_, err = gateManager(t, store).UpdateGlobalBudget(global)
			require.NoError(t, err)
		}
		return store
	}
	none := cost.BudgetLimitsUpdate{}

	t.Run("a cost budget and a volume quota", func(t *testing.T) {
		store := newStore(t, cost.BudgetLimitsUpdate{MaxBudget: new(1000.0), MaxVolumeGB: new(100.0)}, none)
		holdFor(t, store, "p")
		costPart, volumePart, rest := reservedStatus(t, store, "p")
		assert.Contains(t, costPart, costLine)
		assert.Contains(t, costPart, inFlight)
		assert.Contains(t, volumePart, volumeLine)
		assert.NotContains(t, volumePart, inFlight, "listed once")
		assert.Empty(t, rest)
	})
	t.Run("a cost budget", func(t *testing.T) {
		store := newStore(t, cost.BudgetLimitsUpdate{MaxBudget: new(1000.0)}, none)
		holdFor(t, store, "p")
		costPart, volumePart, rest := reservedStatus(t, store, "p")
		assert.Contains(t, costPart, costLine)
		assert.Contains(t, costPart, inFlight)
		assert.NotContains(t, volumePart, "Reserved")
		assert.Empty(t, rest)
	})
	t.Run("a volume quota", func(t *testing.T) {
		store := newStore(t, cost.BudgetLimitsUpdate{MaxVolumeGB: new(100.0)}, none)
		holdFor(t, store, "p")
		costPart, volumePart, rest := reservedStatus(t, store, "p")
		assert.Equal(t, "=== Cost Budget ===\n  No cost budget set (unlimited)\n\n", costPart, "no cost budget counts them")
		assert.Contains(t, volumePart, volumeLine)
		assert.Contains(t, volumePart, inFlight, "the volume quota counts them")
		assert.Less(t, strings.Index(volumePart, "Status:"), strings.Index(volumePart, inFlight), "after its status, as under a cost budget")
		assert.Empty(t, rest)
	})
	t.Run("neither, with a global budget", func(t *testing.T) {
		store := newStore(t, cost.BudgetLimitsUpdate{MaxBudget: new(0.0)}, cost.BudgetLimitsUpdate{MaxBudget: new(1000.0)})
		holdFor(t, store, "p")
		costPart, volumePart, rest := reservedStatus(t, store, "p")
		assert.NotContains(t, costPart, "Reserved")
		assert.NotContains(t, volumePart, "Reserved")
		assert.Contains(t, rest, "=== Budget Gate Reservations ===\n  Reserved:          1 by the budget gate, which no limit of "+
			"this project's counts, having none: the global cost budget counts them until their records do (`cargoship budget "+
			"status --global`)\n"+inFlight)

		// The global status lists them under its cost budget.
		costPart, volumePart, rest = reservedStatus(t, store, "--global")
		assert.Contains(t, costPart, costLine)
		assert.Contains(t, costPart, inFlight)
		assert.NotContains(t, volumePart, "Reserved")
		assert.Empty(t, rest)
	})
	t.Run("neither, with a global volume ceiling", func(t *testing.T) {
		store := newStore(t, cost.BudgetLimitsUpdate{MaxBudget: new(0.0)}, cost.BudgetLimitsUpdate{MaxVolumeGB: new(100.0)})
		holdFor(t, store, "p")
		_, _, rest := reservedStatus(t, store, "p")
		assert.Contains(t, rest, "which no limit of this project's counts, having none: the global volume ceiling counts them "+
			"until their records do (`cargoship budget status --global`)\n")

		// The global status lists them under its volume ceiling.
		costPart, volumePart, rest := reservedStatus(t, store, "--global")
		assert.Equal(t, "=== Cost Budget ===\n  No global cost budget set (unlimited)\n\n", costPart)
		assert.Contains(t, volumePart, volumeLine)
		assert.Contains(t, volumePart, inFlight)
		assert.Empty(t, rest)
	})
	t.Run("neither, and no global limit", func(t *testing.T) {
		store := newStore(t, cost.BudgetLimitsUpdate{MaxBudget: new(1000.0)}, none)
		holdFor(t, store, "p")
		_, err := gateManager(t, store).UpdateProjectBudget("p", cost.BudgetLimitsUpdate{MaxBudget: new(0.0)})
		require.NoError(t, err)
		costPart, volumePart, rest := reservedStatus(t, store, "p")
		assert.NotContains(t, costPart, "Reserved")
		assert.NotContains(t, volumePart, "Reserved")
		assert.Contains(t, rest, "=== Budget Gate Reservations ===\n  Reserved:          1 by the budget gate, which no budget "+
			"counts: neither this project's nor the global one has a limit\n"+inFlight)

		_, _, rest = reservedStatus(t, store, "--global")
		assert.Contains(t, rest, "=== Budget Gate Reservations ===\n  Reserved:          1 by the budget gate, which no global "+
			"limit counts, having none: each is counted by its own project's cost budget or volume quota, where it has one, "+
			"until its record does (`cargoship budget status PROJECT`)\n"+inFlight)
	})
}
