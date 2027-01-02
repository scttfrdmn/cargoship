package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// oldDocsBudgetConfigs are config files that set a budget key the old docs
// told users to write under cost_control, and no release read, by the key
// each sets: docs/guides/config/files.md through v0.45.0, and docs/BUDGET.md
// from v0.7.3 to v0.13.2.
var oldDocsBudgetConfigs = []struct{ key, yaml string }{
	{"cost_control.enabled", "cost_control:\n  enabled: true\n"},
	{"cost_control.enabled", "cost_control:\n  enabled: false\n"},
	{"cost_control.max_budget", "cost_control:\n  max_budget: 10000.0\n"},
	{"cost_control.max_volume_gb", "cost_control:\n  max_volume_gb: 5000.0\n"},
	{"cost_control.volume_alert_threshold", "cost_control:\n  volume_alert_threshold: 0.75\n"},
	{"cost_control.period_type", "cost_control:\n  period_type: \"monthly\"\n"},
	{"cost_control.period_start", "cost_control:\n  period_start: \"2025-01-01\"\n"},
	{"cost_control.period_end", "cost_control:\n  period_end: \"2025-12-31\"\n"},
	{"cost_control.grant_name", "cost_control:\n  grant_name: \"NIH R01 123456\"\n"},
	{"cost_control.enable_rollover", "cost_control:\n  enable_rollover: false\n"},
}

// TestOldDocsBudgetKeys_StopEveryCommand_3063 pins #3063's first item: a
// global budget written from the old docs (enabled, max_budget,
// max_volume_gb and the rest) was never read, and only warned of, while
// #1694 refused the cargoship-cost budgets. Since #3171 every command
// refuses it, exit 2, naming the file, the key and budget set. enabled:
// false is refused too: nothing reads it, so the budgets in the store are
// enforced all the same.
func TestOldDocsBudgetKeys_StopEveryCommand_3063(t *testing.T) {
	for _, c := range oldDocsBudgetConfigs {
		for _, args := range budgetRefusalArgs {
			t.Run(strings.TrimSpace(c.yaml[len("cost_control:\n"):])+" "+args[0], func(t *testing.T) {
				path := unparseableConfigHome(t, c.yaml)
				args := withSource(t, args)
				out, err := runRootAll(t, args...)
				require.Error(t, err, "an old-docs budget key is never read, so %v must refuse:\n%s", args, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "a usage error, exit 2: %v", err)
				for _, want := range []string{path, c.key + " (line 2)", "cargoship budget set"} {
					assert.Contains(t, err.Error(), want)
				}
			})
		}
	}
}

// TestConfigValidate_RefusesTheOldDocsBlocks_3063: the old docs' whole
// cost_control blocks, files.md's and BUDGET.md's, fail config --validate,
// exit 2, each key named, and budget set named once as the way to set a
// budget.
func TestConfigValidate_RefusesTheOldDocsBlocks_3063(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		keys       []string
	}{
		{"files.md through v0.45.0", "aws:\n  region: us-west-2\n  profile: default\n\ncost_control:\n  enabled: true\n" +
			"  max_budget: 10000.0\n  alert_threshold: 0.80\n  max_volume_gb: 5000.0\n  volume_alert_threshold: 0.75\n",
			[]string{"enabled", "max_budget", "alert_threshold", "max_volume_gb", "volume_alert_threshold"}},
		{"BUDGET.md's grant budget", "cost_control:\n  enabled: true\n  max_budget: 250000\n  period_type: \"grant\"\n" +
			"  period_start: \"2025-01-01\"\n  period_end: \"2029-12-31\"\n  grant_name: \"NIH R01 GM123456\"\n  enable_rollover: true\n",
			[]string{"enabled", "max_budget", "period_type", "period_start", "period_end", "grant_name", "enable_rollover"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unparseableConfigHome(t, tc.text)
			out, err := runRootAll(t, "config", "--validate")
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			for _, k := range tc.keys {
				assert.Contains(t, err.Error(), "cost_control."+k+" (line")
			}
			assert.Equal(t, 1, strings.Count(err.Error(), "cargoship budget set"), "%v", err)
		})
	}
}

// TestAMergedInEnabled_StopsEveryCommand_3063: an enabled that a defaults
// block brings into cost_control was warned of as another section's key, and
// the commands ran (#3063). Since #3171 it is refused, exit 2, named with the
// alias that brought it, as is the metrics section that merges the same
// block; the block itself, a template nothing reads in place, is not named.
func TestAMergedInEnabled_StopsEveryCommand_3063(t *testing.T) {
	const text = "d: &d\n  enabled: true\nmetrics:\n  <<: *d\ncost_control:\n  <<: *d\n"
	for _, args := range append([][]string{{"config", "--validate"}}, budgetRefusalArgs...) {
		t.Run(args[0], func(t *testing.T) {
			path := unparseableConfigHome(t, text)
			args := withSource(t, args)
			out, err := runRootAll(t, args...)
			require.Error(t, err, "%v ran:\n%s", args, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "a usage error, exit 2: %v", err)
			for _, want := range []string{path, "cost_control.enabled (line 2, through the alias at line 6)",
				"metrics.enabled (line 2, through the alias at line 4)", "cargoship budget set"} {
				assert.Contains(t, err.Error(), want)
			}
			assert.NotContains(t, err.Error(), "d.enabled", "the block is a template, read through its aliases")
		})
	}
}
