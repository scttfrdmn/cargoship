//go:build integration

package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBudgetGate_RefusesWhenTheStoreCannotBeLoaded pins #1078. upload and
// ghostship run ignored a loadCostManager error and wrote anyway, so a budget
// store that exists but can't be read (since #1053 a corrupt one is
// ErrBudgetStoreCorrupt and is never overwritten) meant no budget was enforced,
// silently. Both must refuse before writing anything, unless --ignore-budget.
func TestBudgetGate_RefusesWhenTheStoreCannotBeLoaded(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test budget gate\n"})

	stores := map[string]func(t *testing.T) string{
		"corrupt store": func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "budgets.json")
			require.NoError(t, os.WriteFile(p, []byte("{not json"), 0o600))
			return p
		},
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		stores["unreadable store"] = func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "budgets.json")
			require.NoError(t, os.WriteFile(p, []byte(`{"version":1,"project_budgets":{}}`), 0o600))
			require.NoError(t, os.Chmod(p, 0o000))
			t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
			return p
		}
	}

	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CARGOSHIP_BUDGET_STORE", store(t))

			for _, tc := range []struct {
				name   string
				prefix string
				run    func(prefix string, extra ...string) error
			}{
				{"upload", "gate-upload", func(prefix string, extra ...string) error {
					c := NewUploadCmd()
					var out bytes.Buffer
					c.SetOut(&out)
					c.SetErr(&out)
					c.SilenceUsage = true
					c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, extra...))
					return c.Execute()
				}},
				{"sync", "gate-sync", func(prefix string, extra ...string) error { // #991
					c := NewSyncCmd()
					var out bytes.Buffer
					c.SetOut(&out)
					c.SetErr(&out)
					c.SilenceUsage = true
					c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, extra...))
					return c.Execute()
				}},
				{"ghostship run", "gate-ghostship", func(prefix string, extra ...string) error {
					c := NewGhostshipCmd()
					var out bytes.Buffer
					c.SetOut(&out)
					c.SetErr(&out)
					c.SilenceUsage = true
					c.SetArgs(append([]string{"run", src, "s3://" + e.bucket + "/" + prefix,
						"--writer-id", "gate-1", "--once", "--region", testRegion}, extra...))
					return c.Execute()
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					prefix := fmt.Sprintf("%s-%d", tc.prefix, time.Now().UnixNano())
					err := tc.run(prefix)
					require.Error(t, err, "%s must refuse when the budget store can't be loaded", tc.name)
					assert.Contains(t, err.Error(), "--ignore-budget", "the error must say how to proceed anyway")
					assert.Empty(t, e.keys(t, prefix), "nothing may be written when budgets can't be enforced")

					require.NoError(t, tc.run(prefix, "--ignore-budget"), "--ignore-budget skips the check")
					assert.NotEmpty(t, e.keys(t, prefix))
				})
			}
		})
	}
}
