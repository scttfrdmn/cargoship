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
// with an alert_threshold of 0, so a release's threshold fallback sees
// nothing new, and with the budget's cost limit as its max_budget, which a
// release before v0.47.0 projects against
// (TestOldBinaryProjectsThisBuildsBudgetAsItsOwn). Each released binary's upload,
// `budget set` of another project and trim at the record cap keep every
// period byte-for-byte (as compacted JSON), and this build then reads each
// window as it set it.
//
// A release's `budget set` of the project itself keeps the period from
// v0.47.0 (#1307: it changes only the limits passed), max_budget included,
// which doesn't follow that release's new limit until this build next sets
// the budget; only a release before v0.47.0 reads it. One before v0.47.0
// rebuilds the whole budget from its flags, so the period is dropped and the
// window is lifetime, which counts the most and so errs high; the other
// projects' periods are kept.
func TestOldBinaryKeepsTheBudgetPeriod(t *testing.T) {
	forEachReleaseAndStore(t, func(t *testing.T, old string, s *budgetStore) {
		s.run(t, currentBin, "budget", "set", "p", "--cost", "100000", "--volume", "100000",
			"--period", "fixed", "--start", "2026-07-01", "--end", "2027-06-30")
		s.run(t, currentBin, "budget", "set", "q", "--cost", "10")
		s.run(t, currentBin, "budget", "set", "y", "--cost", "10", "--period", "annual")
		want := s.budgetPeriods(t)
		require.Equal(t, map[string]string{
			"p": `{"type":"custom","start_date":"2026-07-01T00:00:00Z","end_date":"2027-06-30T00:00:00Z","max_budget":100000,"alert_threshold":0}`,
			"q": `{"type":"monthly","max_budget":10,"alert_threshold":0}`,
			"y": `{"type":"yearly","max_budget":10,"alert_threshold":0}`,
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

// projection is what a release's `budget status` reports of a project's
// projection: --json's will_exceed_budget, over_budget and alert_triggered
// (or that --json failed, as a release before #1030 does for a budget with
// no cost limit, whose usage it divides by 0), and the text's Status lines.
type projection struct {
	JSON   string
	Status []string
}

// projectionOf is bin's projection of project p in s.
func (s *budgetStore) projectionOf(t *testing.T, bin, p string) projection {
	t.Helper()
	var pr projection
	if _, stdout, stderr, err := s.try(bin, "budget", "status", p, "--json"); err != nil {
		pr.JSON = "failed"
		t.Logf("%s budget status %s --json failed: %v\n%s%s", binName(bin), p, err, stdout, stderr)
	} else {
		var st struct {
			WillExceed *bool `json:"will_exceed_budget"`
			Over       *bool `json:"over_budget"`
			Alert      *bool `json:"alert_triggered"`
		}
		require.NoError(t, decodeJSON(stdout, &st), stdout)
		require.NotNil(t, st.WillExceed, "%s reports will_exceed_budget:\n%s", binName(bin), stdout)
		pr.JSON = fmt.Sprintf("will_exceed_budget=%v over_budget=%v alert_triggered=%v",
			*st.WillExceed, st.Over != nil && *st.Over, st.Alert != nil && *st.Alert)
	}
	for line := range strings.Lines(s.run(t, bin, "budget", "status", p)) {
		if l := strings.TrimSpace(line); strings.HasPrefix(l, "Status:") || strings.Contains(l, "unlimited") {
			pr.Status = append(pr.Status, strings.Join(strings.Fields(l), " "))
		}
	}
	return pr
}

// TestOldBinaryProjectsThisBuildsBudgetAsItsOwn is #1857's review I1. Every
// project budget this build creates has a budget_period (monthly, P2), and a
// release before v0.47.0 projects a project's spend against the period's
// max_budget, not the budget's own (BudgetPeriod.WillExceedBudget). With the
// period's max_budget 0, v0.44.0 and v0.14.0 reported "WILL EXCEED" for any
// spend, and their `fleet monitor` alerted on every pass. This build writes
// the period's max_budget as the budget's cost limit, and keeps it in step,
// so each release projects a budget this build created as one it created
// itself: the same will_exceed_budget and Status lines, with a cost limit and
// without one, and after this build changes the limit.
func TestOldBinaryProjectsThisBuildsBudgetAsItsOwn(t *testing.T) {
	forEachReleaseAndStore(t, func(t *testing.T, old string, s *budgetStore) {
		pairs := []struct {
			ours, theirs string
			limits       []string
		}{
			{"q", "o", []string{"--cost", "1000"}},
			{"qv", "ov", []string{"--volume", "1000"}},
			{"qb", "ob", []string{"--cost", "1000", "--volume", "1000"}},
		}
		for _, p := range pairs {
			s.run(t, currentBin, append([]string{"budget", "set", p.ours}, p.limits...)...)
			s.run(t, old, append([]string{"budget", "set", p.theirs}, p.limits...)...)
			s.upload(t, old, p.ours)
			s.upload(t, old, p.theirs)
		}
		compare := func(did string) {
			t.Helper()
			for _, p := range pairs {
				theirs, ours := s.projectionOf(t, old, p.theirs), s.projectionOf(t, old, p.ours)
				require.NotEmpty(t, theirs.Status, "%s prints a status, or the case tests nothing", binName(old))
				assert.Equal(t, theirs, ours, "%s: %s projects %s, which this build created, as %s, which it created (%v)",
					did, binName(old), p.ours, p.theirs, p.limits)
			}
		}
		compare("created")
		periods := s.budgetPeriods(t)
		assert.Equal(t, `{"type":"monthly","max_budget":1000,"alert_threshold":0}`, periods["q"])
		assert.Equal(t, `{"type":"monthly","max_budget":0,"alert_threshold":0}`, periods["qv"])

		// A limit below the spend: this build's change of the limit reaches
		// the period, or the release still projects against the old one.
		s.run(t, currentBin, "budget", "set", "q", "--cost", "0.000000001")
		s.run(t, old, "budget", "set", "o", "--cost", "0.000000001")
		compare("limit changed")
		assert.Equal(t, `{"type":"monthly","max_budget":1e-9,"alert_threshold":0}`, s.budgetPeriods(t)["q"])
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
