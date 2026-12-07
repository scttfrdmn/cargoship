//go:build integration

package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBudgetCheckedCommands_RefuseBudgetsInTheConfigFile pins #1694 on each
// command the budget gate guards: with a budget in the config file, which
// CargoShip doesn't read, upload, sync, ghostship run, create upload and
// migrate wrote with no budget enforced, after a warning. Each now refuses,
// exit 2, before writing anything; --ignore-budget runs it.
func TestBudgetCheckedCommands_RefuseBudgetsInTheConfigFile(t *testing.T) {
	unparseableConfigHome(t, "cost_control:\n  max_monthly_budget: 500\n  project_budgets:\n    lab:\n      max_volume_gb: 50\n")
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test file budgets\n"})
	legacy := fmt.Sprintf("legacy/file-budget-%d.tar.gz", time.Now().UnixNano())
	putLegacyArchive(t, e, legacy, migrateSource("file-budget"))

	for _, tc := range []struct {
		name   string
		action string
		run    func(prefix string, extra ...string) error
	}{
		{"upload", "upload", func(prefix string, extra ...string) error {
			c := NewUploadCmd()
			var out bytes.Buffer
			c.SetOut(&out)
			c.SetErr(&out)
			c.SilenceUsage = true
			c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, extra...))
			return c.Execute()
		}},
		{"sync", "sync", func(prefix string, extra ...string) error {
			c := NewSyncCmd()
			var out bytes.Buffer
			c.SetOut(&out)
			c.SetErr(&out)
			c.SilenceUsage = true
			c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, extra...))
			return c.Execute()
		}},
		{"ghostship run", "run", func(prefix string, extra ...string) error {
			c := NewGhostshipCmd()
			var out bytes.Buffer
			c.SetOut(&out)
			c.SetErr(&out)
			c.SilenceUsage = true
			c.SetArgs(append([]string{"run", src, "s3://" + e.bucket + "/" + prefix,
				"--writer-id", "file-budget-1", "--once", "--region", testRegion}, extra...))
			return c.Execute()
		}},
		{"create upload", "upload", func(prefix string, extra ...string) error {
			_, err := e.createUpload(t, append([]string{src, "--prefix", prefix}, extra...)...)
			return err
		}},
		{"migrate", "migrate", func(prefix string, extra ...string) error {
			_, err := e.runMigrate(t, legacy, prefix, extra...)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("file-budget-%d", time.Now().UnixNano())
			err := tc.run(prefix)
			require.Error(t, err, "%s must refuse while the config file sets a budget it doesn't read", tc.name)
			assert.True(t, errors.Is(err, ErrUsage), "a usage error, exit 2: %v", err)
			for _, want := range []string{"refusing to " + tc.action, "cost_control.max_monthly_budget",
				"cost_control.project_budgets.lab.max_volume_gb", "cargoship budget set", "--ignore-budget"} {
				assert.Contains(t, err.Error(), want)
			}
			assert.Empty(t, e.keys(t, prefix), "nothing may be written")

			require.NoError(t, tc.run(prefix, "--ignore-budget"), "--ignore-budget skips the check")
			assert.NotEmpty(t, e.keys(t, prefix))
		})
	}
}
