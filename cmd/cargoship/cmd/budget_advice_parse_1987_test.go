package cmd

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// adviceWords is the words of each of cmds, `cargoship …` commands, as
// each shell a user of this platform runs reads them (#2046): sh, bash and
// zsh on Unix, PowerShell on Windows, through which the test binary gets
// them. Each shell must read the same words. #2046 review: each shell is
// started once for them all, as PowerShell takes a second or more to start
// on Windows.
func adviceWords(t *testing.T, cmds []string) map[string][]string {
	t.Helper()
	lines := make([]string, len(cmds))
	for i, c := range cmds {
		args, ok := strings.CutPrefix(c, "cargoship ")
		require.True(t, ok, "%q is a cargoship command", c)
		lines[i] = args
	}
	words := map[string][]string{}
	for i, sh := range testutil.Shells(t) {
		all := testutil.ShellWordsEach(t, sh, lines)
		for j, c := range cmds {
			w := append([]string{"cargoship"}, all[j]...)
			if i > 0 && !slices.Equal(w, words[c]) {
				t.Fatalf("%s reads %q as %q, and another shell as %q", sh, c, w, words[c])
			}
			words[c] = w
		}
	}
	return words
}

// adviceCommands is each command message gives on a line of its own, as
// "  cargoship budget set …".
func adviceCommands(message string) []string {
	var cmds []string
	for _, line := range strings.Split(message, "\n") {
		if c, ok := strings.CutPrefix(line, "  cargoship budget set "); ok {
			cmds = append(cmds, "cargoship budget set "+c)
		}
	}
	return cmds
}

// TestBudgetAdvice_TheCommandsRunAsTheyRead (#1987 review, round 3): each
// command the gate's refusals and `budget status` name, split into words as
// a shell splits it and run through `budget`, changes the budget it names,
// and no other. Project IDs that start with "-" or "=", or hold a quote and
// a space, are each one word after "--". Before, the commands put the ID
// first, where "-x" read as a flag.
func TestBudgetAdvice_TheCommandsRunAsTheyRead(t *testing.T) {
	ended := cost.Window{Type: cost.WindowFixed, Start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// A lifetime budget whose data alone is over it: the refusal says to
	// raise it, and how to count a window instead.
	over := &cost.Projection{Window: cost.Window{Type: cost.WindowLifetime}, At: at, End: at.AddDate(0, 1, 0), ExistingEnd: at.AddDate(0, 1, 0),
		NewEnd: at.AddDate(0, 1, 0), Accrued: pricelist.NewAmount(5, 5)}

	// #2046: and IDs with what PowerShell and cmd.exe act on.
	ids := []string{"p1", "-x", "it's mine", "=p", "it’s 100% ^&", "café", ""}
	sources := make([]map[string][]string, len(ids))
	var all []string
	for i, id := range ids {
		sources[i] = map[string][]string{
			"the ended window": adviceCommands((&cost.BudgetWindowEndedError{ProjectID: id, Window: ended}).Error()),
			"the refusal": adviceCommands((&cost.BudgetExceededError{ProjectID: id, MaxBudget: 1, Overage: 4, Currency: "USD",
				ProjectedSpend: 5, Projection: over}).Error()),
		}
		require.Len(t, sources[i]["the ended window"], 2, "%q: a new window, or lifetime", id)
		require.Len(t, sources[i]["the refusal"], 2, "%q: raise the budget, or count a window", id)
		if id != "" {
			sources[i]["budget status"] = []string{"cargoship " + projectMonthHint(id)}
		}
		for _, cmds := range sources[i] {
			all = append(all, cmds...)
		}
	}
	words := adviceWords(t, all)
	for i, id := range ids {
		name := id
		if id == "" {
			name = "the global budget"
		}
		t.Run(name, func(t *testing.T) {
			for source, cmds := range sources[i] {
				for _, c := range cmds {
					t.Run(source+": "+c, func(t *testing.T) {
						runAdvice(t, id, words[c])
					})
				}
			}
		})
	}
}

// runAdvice runs words, the words of a `cargoship budget set` command for
// project id's budget ("" for the global one) as a shell reads it
// (adviceWords), against a fresh store holding that budget alone, $100
// with a fixed window, and checks that the command changed it, and that
// the store holds no other budget.
func runAdvice(t *testing.T, id string, words []string) {
	t.Helper()
	require.GreaterOrEqual(t, len(words), 3)
	require.Equal(t, []string{"cargoship", "budget", "set"}, words[:3])
	args := slices.Clone(words[2:])
	for i := range args {
		if args[i] == "USD" && i > 0 && args[i-1] == "--cost" {
			args[i] = "250" // the placeholder for a new limit
		}
	}

	store, sibling := windowStore(t)
	start, end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
	period := &cargoconfig.BudgetPeriod{Type: cargoconfig.BudgetPeriodCustom, StartDate: &start, EndDate: &end, MaxBudget: 100}
	state := cost.LedgerState{Version: cost.StoreVersion, ProjectBudgets: map[string]cargoconfig.ProjectBudget{}}
	if id == "" {
		state.GlobalBudget = &cargoconfig.GlobalBudget{MaxBudget: 100}
	} else {
		state.ProjectBudgets[id] = cargoconfig.ProjectBudget{ProjectID: id, MaxBudget: 100, BudgetPeriod: period}
	}
	doc, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(store, doc, 0o600))

	runBudgetSetCmd(t, args...)

	limits, got := readStoreLimits(t, store, id)
	if id == "" {
		assert.Empty(t, got.ProjectBudgets, "no project budget was made")
	} else {
		assert.Equal(t, []string{id}, slices.Sorted(maps.Keys(got.ProjectBudgets)), "only %q's budget", id)
	}
	stored := func() string {
		if id == "" {
			return storedGlobalPeriod(t, sibling)
		}
		return storedProjectPeriod(t, store, id)
	}
	switch {
	case slices.Contains(args, "--cost"):
		assert.Equal(t, 250.0, limits.cost, "the cost limit is raised")
	case slices.Contains(args, "monthly"):
		var p struct{ Type string }
		require.NoError(t, json.Unmarshal([]byte(stored()), &p), "a window is stored")
		assert.Equal(t, "monthly", p.Type, "the window is monthly")
	case slices.Contains(args, "lifetime"):
		if id != "" {
			assert.Empty(t, stored(), "a lifetime window stores no period")
		}
	default:
		t.Fatalf("a command this test doesn't know: %q", words)
	}
}
