//go:build compat

package compat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// budgetPeriods is each project budget's budget_period in s, compacted JSON
// by project ("" for a budget with none): the local file's project_budgets,
// or each S3 project object's budget.
func (s *budgetStore) budgetPeriods(t *testing.T) map[string]string {
	t.Helper()
	budgets := map[string]map[string]json.RawMessage{}
	if s.kind == "local" {
		data, err := os.ReadFile(s.file)
		require.NoError(t, err)
		var doc struct {
			ProjectBudgets map[string]map[string]json.RawMessage `json:"project_budgets"`
		}
		require.NoError(t, json.Unmarshal(data, &doc))
		budgets = doc.ProjectBudgets
	} else {
		for k, data := range s.snapshot(t) {
			if !strings.HasPrefix(k, "projects/") || !strings.HasSuffix(k, ".json") {
				continue
			}
			var doc struct {
				Budget map[string]json.RawMessage `json:"budget"`
			}
			require.NoError(t, json.Unmarshal(data, &doc), k)
			budgets[strings.TrimSuffix(strings.TrimPrefix(k, "projects/"), ".json")] = doc.Budget
		}
	}
	out := map[string]string{}
	for p, b := range budgets {
		raw := b["budget_period"]
		if len(raw) == 0 {
			out[p] = ""
			continue
		}
		var c bytes.Buffer
		require.NoError(t, json.Compact(&c, raw), p)
		out[p] = c.String()
	}
	return out
}

// TestOldBinaryKeepsTheBudgetPeriod is #1474's compat case: a project's
// window is its budget's budget_period, a field every release since v0.14.0
// has, never validates on load, and keeps on rewrite. This build writes it
// with max_budget and alert_threshold 0, so a release's grant-name and
// threshold fallback see nothing new. Each released binary's upload,
// `budget set` of another project and trim at the record cap keep every
// period byte-for-byte (as compacted JSON), and this build then reads each
// window as it set it.
//
// A release's `budget set` of the project itself keeps the period from
// v0.47.0 (#1307: it changes only the limits passed). One before rebuilds the
// whole budget from its flags, so the period is dropped and the window is
// lifetime, which counts the most and so errs high; the other projects'
// periods are kept.
func TestOldBinaryKeepsTheBudgetPeriod(t *testing.T) {
	forEachReleaseAndStore(t, func(t *testing.T, old string, s *budgetStore) {
		s.run(t, currentBin, "budget", "set", "p", "--cost", "100000", "--volume", "100000",
			"--period", "fixed", "--start", "2026-07-01", "--end", "2027-06-30")
		s.run(t, currentBin, "budget", "set", "q", "--cost", "10")
		s.run(t, currentBin, "budget", "set", "y", "--cost", "10", "--period", "annual")
		want := s.budgetPeriods(t)
		require.Equal(t, map[string]string{
			"p": `{"type":"custom","start_date":"2026-07-01T00:00:00Z","end_date":"2027-06-30T00:00:00Z","max_budget":0,"alert_threshold":0}`,
			"q": `{"type":"monthly","max_budget":0,"alert_threshold":0}`,
			"y": `{"type":"yearly","max_budget":0,"alert_threshold":0}`,
		}, want, "this build's periods, or the case tests nothing")

		check := func(did string) {
			t.Helper()
			got := s.budgetPeriods(t)
			for _, p := range slices.Sorted(maps.Keys(want)) {
				assert.Equal(t, want[p], got[p], "%s's %s kept %s's budget_period", binName(old), did, p)
			}
		}
		s.upload(t, old, "p")
		check("upload")
		s.run(t, old, "budget", "set", "r", "--cost", "10", "--volume", "10")
		check("budget set of another project")

		// This build fills the store to the record cap, and the old binary's
		// upload trims it.
		m := s.manager(t)
		craftBulk(m, bulkStart(), 0, capRecords)
		persist(t, m)
		before := len(s.records(t))
		s.upload(t, old, "p")
		require.Less(t, len(s.records(t)), before+1, "%s trimmed the store at the cap, or the step tests nothing", binName(old))
		check("trim")

		s.run(t, old, "budget", "set", "q", "--cost", "20", "--volume", "20")
		qWindow := "monthly"
		if !atLeast(t, binName(old), 0, 47) {
			want["q"], qWindow = "", "lifetime"
		}
		check("budget set of the project")

		var st struct {
			Window struct {
				Type, Start, End string
			} `json:"window"`
		}
		for p, w := range map[string][3]string{
			"p": {"fixed", "2026-07-01", "2027-06-30"},
			"y": {"yearly", "", ""},
			"q": {qWindow, "", ""},
		} {
			out := s.run(t, currentBin, "budget", "status", p, "--json")
			require.NoError(t, decodeJSON(out, &st), out)
			assert.Equal(t, w[0], st.Window.Type, "this build reads %s's window", p)
			if w[1] != "" {
				assert.Equal(t, w[1], st.Window.Start, p)
				assert.Equal(t, w[2], st.Window.End, p)
			}
		}
	})
}

// atLeast reports whether version, a release's vX.Y.Z, is vmajor.minor.0 or
// later.
func atLeast(t *testing.T, version string, major, minor int) bool {
	t.Helper()
	var x, y, z int
	_, err := fmt.Sscanf(version, "v%d.%d.%d", &x, &y, &z)
	require.NoError(t, err, version)
	return x > major || x == major && y >= minor
}
