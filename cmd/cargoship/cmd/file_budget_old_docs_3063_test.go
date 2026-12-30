package cmd

import (
	"context"
	"errors"
	"io"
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

// TestLoadBudgetGate_RefusesTheOldDocsBudgetKeys_3063 pins #3063's first
// item: a global budget written from the old docs (enabled, max_budget,
// max_volume_gb and the rest) was never read, and only warned of, while
// #1694 refused the cargoship-cost budgets. Every budget-checked command
// refuses it the same way, exit 2, naming the key and budget set.
// enabled: false is refused too: nothing reads it, so the budgets in the
// store are enforced all the same, and --ignore-budget is the way to run
// without them.
func TestLoadBudgetGate_RefusesTheOldDocsBudgetKeys_3063(t *testing.T) {
	for _, c := range oldDocsBudgetConfigs {
		t.Run(strings.TrimSpace(c.yaml[len("cost_control:\n"):]), func(t *testing.T) {
			path := unparseableConfigHome(t, c.yaml)
			mgr, err := loadBudgetGate(context.Background(), io.Discard, "upload")
			require.Error(t, err, "an old-docs budget key is never read, so the gate must refuse")
			assert.Nil(t, mgr)
			assert.True(t, errors.Is(err, ErrUsage), "a usage error, exit 2: %v", err)
			for _, want := range []string{"refusing to upload", path, c.key, "cargoship budget set", "--ignore-budget"} {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

// TestConfigValidate_RefusesTheOldDocsBlocks_3063: the old docs' whole
// cost_control blocks, files.md's and BUDGET.md's, fail config --validate,
// exit 2, each key named as a budget the writers refuse.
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
				assert.Contains(t, out, "cost_control."+k+" sets a budget, which CargoShip doesn't read from the config file")
			}
		})
	}
}

// TestLoadBudgetGate_AMergedInEnabledDoesntRefuse_3063: an enabled a
// defaults block brings into cost_control is magika's or metrics' key, not
// the old docs' budget switch. It is warned of as ignored there, and the
// budget-checked commands run, as in v0.56.0; config --validate passes it.
func TestLoadBudgetGate_AMergedInEnabledDoesntRefuse_3063(t *testing.T) {
	const text = "d: &d\n  enabled: true\nmetrics:\n  <<: *d\ncost_control:\n  <<: *d\n"
	unparseableConfigHome(t, text)
	mgr, err := loadBudgetGate(context.Background(), io.Discard, "upload")
	require.NoError(t, err)
	assert.NotNil(t, mgr)
	out, err := runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)
	assert.Contains(t, out, "cost_control.enabled (line 2, through the alias at line 6) is ignored here: "+
		"it is a key of metrics, which takes it from the same block, and no release read cost_control's")
}
