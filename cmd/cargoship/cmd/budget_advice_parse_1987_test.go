package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// adviceWords splits s into words as a POSIX shell reads the quoting
// shellarg.Quote writes: single quotes, and a backslash outside them. A
// character a shell would act on, unquoted, is an error: a quote left open,
// one of "$`;&|<>()*?[]{}!, or a #, ~ or = that starts a word (zsh expands
// a leading =).
func adviceWords(s string) ([]string, error) {
	var words []string
	var w strings.Builder
	in, quoted := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quoted:
			if c == '\'' {
				quoted = false
			} else {
				w.WriteByte(c)
			}
		case c == '\'':
			quoted, in = true, true
		case c == '\\':
			if i+1 == len(s) {
				return nil, errors.New("a trailing backslash")
			}
			i++
			w.WriteByte(s[i])
			in = true
		case c == ' ' || c == '\t':
			if in {
				words = append(words, w.String())
				w.Reset()
				in = false
			}
		case strings.IndexByte("\"$`;&|<>()*?[]{}!", c) >= 0, !in && strings.IndexByte("#~=", c) >= 0:
			return nil, fmt.Errorf("%q unquoted in %q", c, s)
		default:
			w.WriteByte(c)
			in = true
		}
	}
	if quoted {
		return nil, fmt.Errorf("a quote left open in %q", s)
	}
	if in {
		words = append(words, w.String())
	}
	return words, nil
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

	for _, id := range []string{"p1", "-x", "it's mine", "=p", ""} {
		name := id
		if id == "" {
			name = "the global budget"
		}
		t.Run(name, func(t *testing.T) {
			sources := map[string][]string{
				"the ended window": adviceCommands((&cost.BudgetWindowEndedError{ProjectID: id, Window: ended}).Error()),
				"the refusal": adviceCommands((&cost.BudgetExceededError{ProjectID: id, MaxBudget: 1, Overage: 4, Currency: "USD",
					ProjectedSpend: 5, Projection: over}).Error()),
			}
			require.Len(t, sources["the ended window"], 2, "a new window, or lifetime")
			require.Len(t, sources["the refusal"], 2, "raise the budget, or count a window")
			if id != "" {
				sources["budget status"] = []string{"cargoship " + projectMonthHint(id)}
			}
			for source, cmds := range sources {
				for _, c := range cmds {
					t.Run(source+": "+c, func(t *testing.T) {
						runAdvice(t, id, c)
					})
				}
			}
		})
	}
}

// runAdvice runs c, a `cargoship budget set` command for project id's
// budget ("" for the global one), against a fresh store holding that budget
// alone, $100 with a fixed window, and checks that c changed it, and that
// the store holds no other budget.
func runAdvice(t *testing.T, id, c string) {
	t.Helper()
	words, err := adviceWords(c)
	require.NoError(t, err, "a shell reads %q as written", c)
	require.GreaterOrEqual(t, len(words), 3)
	require.Equal(t, []string{"cargoship", "budget", "set"}, words[:3])
	args := words[2:]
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
		t.Fatalf("a command this test doesn't know: %q", c)
	}
}
