//go:build integration

package cmd

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBudgetCheckedCommands_RefuseBudgetsInTheConfigFile pins #1694 on each
// command the budget gate guards: with a budget in the config file, which
// CargoShip doesn't read, upload, sync, ghostship run, create upload and
// migrate wrote with no budget enforced, after a warning. #1694 made the
// gate refuse, and --ignore-budget ran them. Since #3171 every command
// refuses the file, exit 2, before writing anything, --ignore-budget or not;
// without the budgets the file runs.
func TestBudgetCheckedCommands_RefuseBudgetsInTheConfigFile(t *testing.T) {
	const budgets = "cost_control:\n  max_monthly_budget: 500\n  project_budgets:\n    lab:\n      max_volume_gb: 50\n"
	path := unparseableConfigHome(t, budgets)
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test file budgets\n"})
	legacy := fmt.Sprintf("legacy/file-budget-%d.tar.gz", time.Now().UnixNano())
	putLegacyArchive(t, e, legacy, migrateSource("file-budget"))
	dest := func(prefix string) string { return "s3://" + e.bucket + "/" + prefix }

	for _, tc := range []struct {
		name string
		args func(prefix string) []string
	}{
		{"upload", func(prefix string) []string {
			return []string{"upload", src, dest(prefix), "--region", testRegion, "--quiet"}
		}},
		{"sync", func(prefix string) []string {
			return []string{"sync", src, dest(prefix), "--region", testRegion, "--quiet"}
		}},
		{"ghostship run", func(prefix string) []string {
			return []string{"ghostship", "run", src, dest(prefix), "--writer-id", "file-budget-1", "--once", "--region", testRegion}
		}},
		{"create upload", func(prefix string) []string {
			return []string{"create", "upload", src, "--prefix", prefix, "--bucket", e.bucket, "--region", testRegion,
				"--quiet", "--progress-format", "text", "--workers", "2"}
		}},
		{"migrate", func(prefix string) []string {
			return []string{"migrate", dest(legacy), dest(prefix), "--region", testRegion, "--quiet",
				"--temp-dir", t.TempDir(), "--shard-count", "2"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte(floored(budgets)), 0o600))
			prefix := fmt.Sprintf("file-budget-%d", time.Now().UnixNano())
			for _, extra := range [][]string{nil, {"--ignore-budget"}} {
				out, err := runRootAll(t, append(tc.args(prefix), extra...)...)
				require.Error(t, err, "%s %v must refuse while the config file sets a budget it doesn't read:\n%s",
					tc.name, extra, out)
				assert.True(t, errors.Is(err, ErrUsage), "a usage error, exit 2: %v", err)
				for _, want := range []string{path, "cost_control.max_monthly_budget (line 2)",
					"cost_control.project_budgets.lab.max_volume_gb (line 5)", "cargoship budget set"} {
					assert.Contains(t, err.Error(), want)
				}
				assert.Empty(t, e.keys(t, prefix), "nothing may be written")
			}

			require.NoError(t, os.WriteFile(path, []byte(floored("")), 0o600))
			out, err := runRootAll(t, append(tc.args(prefix), "--ignore-budget")...)
			require.NoError(t, err, "without the budgets the file runs:\n%s", out)
			assert.NotEmpty(t, e.keys(t, prefix))
		})
	}
}
