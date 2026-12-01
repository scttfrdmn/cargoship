//go:build integration

package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetStore_GatesEnforceTheConfiguredStore pins #1330 end to end: a
// budget set with `budget set P --store X` was never enforced, because the
// upload, sync and ghostship run gates read only CARGOSHIP_BUDGET_STORE or the
// default store. With cost_control.budget_store_location naming X, and no env
// var, an over-budget run must be refused before it writes anything. Both kinds
// of store: a local file, and an s3:// store (in the emulator).
func TestBudgetStore_GatesEnforceTheConfiguredStore(t *testing.T) {
	e := newUploadEmulator(t)
	src := budgetSource(t)

	stores := map[string]func(t *testing.T) string{
		"local store": func(t *testing.T) string { return filepath.Join(t.TempDir(), "team", "budgets.json") },
		"s3 store":    func(t *testing.T) string { return fmt.Sprintf("s3://%s/budgets-%d", e.bucket, time.Now().UnixNano()) },
	}
	for kind, newStore := range stores {
		t.Run(kind, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				project string
				run     func(prefix, project string) error
			}{
				{"upload", "p1330-upload", func(prefix, project string) error {
					return runGated(NewUploadCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--quiet", "--project", project)
				}},
				{"sync", "p1330-sync", func(prefix, project string) error {
					return runGated(NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--quiet", "--project", project)
				}},
				{"ghostship run", "p1330-w1", func(prefix, project string) error {
					return runGated(NewGhostshipCmd(), "run", src, "s3://"+e.bucket+"/"+prefix,
						"--writer-id", project, "--once", "--region", testRegion)
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					store := newStore(t)
					def := budgetStoreHome(t, store)
					cargoconfig.ClearGlobalCache()
					t.Cleanup(cargoconfig.ClearGlobalCache)
					runBudgetStore(t, "set", tc.project, "--volume", tinyGB, "--store", store)
					// An S3 store keeps a local copy in the default store file. Remove
					// it, as on another machine that shares only the S3 store: the
					// gate must read the store itself.
					if err := os.Remove(def); err != nil && !errors.Is(err, fs.ErrNotExist) {
						require.NoError(t, err)
					}

					prefix := fmt.Sprintf("store1330-%d", time.Now().UnixNano())
					err := tc.run(prefix, tc.project)
					var quota *cost.VolumeQuotaExceededError
					require.True(t, errors.As(err, &quota),
						"%s must enforce the budget in the configured store %s, got %v", tc.name, store, err)
					assert.Equal(t, tc.project, quota.ProjectID)
					assert.Empty(t, dataKeys(e.keys(t, prefix)), "nothing may be written over the budget")
				})
			}
		})
	}
}

// TestBudgetStore_SetWarnsWhenTheGatesReadAnotherStore: with no config key and
// no env var, `budget set --store X` can't make the gates enforce from X, so it
// says which store they read instead, for both kinds of store.
func TestBudgetStore_SetWarnsWhenTheGatesReadAnotherStore(t *testing.T) {
	e := newUploadEmulator(t)
	for kind, store := range map[string]func(t *testing.T) string{
		"local store": func(t *testing.T) string { return filepath.Join(t.TempDir(), "team", "budgets.json") },
		"s3 store":    func(t *testing.T) string { return fmt.Sprintf("s3://%s/budgets-%d", e.bucket, time.Now().UnixNano()) },
	} {
		t.Run(kind, func(t *testing.T) {
			spec := store(t)
			def := budgetStoreHome(t, "")
			cargoconfig.ClearGlobalCache()
			t.Cleanup(cargoconfig.ClearGlobalCache)
			stderr := runBudgetStore(t, "set", "p1330-warn", "--volume", tinyGB, "--store", spec)
			for _, want := range []string{spec, def, "CARGOSHIP_BUDGET_STORE", "cost_control.budget_store_location"} {
				assert.Contains(t, stderr, want, "budget set --store must say which store the gates enforce from")
			}
		})
	}
}

// dataKeys drops the status object ghostship run writes for every cycle,
// refused or not, from keys.
func dataKeys(keys []string) []string {
	var out []string
	for _, k := range keys {
		if !strings.HasSuffix(k, "/status.json") {
			out = append(out, k)
		}
	}
	return out
}

// runGated runs c with args, its output discarded, and returns its error.
func runGated(c *cobra.Command, args ...string) error {
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	c.SetArgs(args)
	return c.Execute()
}
