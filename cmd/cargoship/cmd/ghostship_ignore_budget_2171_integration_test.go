//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipRun_IgnoreBudgetStillRecordsTheCycle pins #2171. `ghostship
// run --ignore-budget` is to skip the per-writer budget check, as `sync
// --ignore-budget` does. It also skipped recording each cycle's cost: the
// agent loaded no cost manager under the flag, and a cycle records only with
// one. So with a budget store, the ledger never opened an entry for what the
// agent stored, and the writer's spend and volume erred low. Now the check is
// skipped, and the cycle is recorded under the writer.
func TestGhostshipRun_IgnoreBudgetStillRecordsTheCycle(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	const writer = "w-2171"
	runBudgetCmd(t, "set", writer, "--volume", tinyGB) // a quota the cycle is over
	src := budgetSource(t)
	prefix := fmt.Sprintf("ghostship-2171-%d", time.Now().UnixNano())

	var out bytes.Buffer
	c := NewGhostshipCmd()
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	c.SetArgs([]string{"run", src, "s3://" + e.bucket + "/" + prefix,
		"--writer-id", writer, "--once", "--region", testRegion, "--ignore-budget"})
	require.NoError(t, c.Execute(), "--ignore-budget skips the check: %s", out.String())
	require.NotEmpty(t, e.keys(t, prefix), "the cycle stored the source")

	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	var of []string
	for _, en := range mgr.AccrualLedger().Entries {
		if en.Project == writer {
			of = append(of, en.UploadID)
		}
	}
	assert.NotEmpty(t, of, "the cycle's ledger entry is opened under the writer: %s", out.String())
	assert.Positive(t, recordedVolumeGB(t, writer), "and the writer's volume counts it")
}

// TestGhostshipRun_IgnoreBudgetSaysAStoreItCantRecordInto: under
// --ignore-budget a budget store that can't be loaded doesn't refuse the run
// (#1078), but no cycle can then be recorded into it, which the run says
// (#2171), as `sync --ignore-budget` says it of its record.
func TestGhostshipRun_IgnoreBudgetSaysAStoreItCantRecordInto(t *testing.T) {
	e := newUploadEmulator(t)
	store := filepath.Join(t.TempDir(), "budgets.json")
	require.NoError(t, os.WriteFile(store, []byte("{not json"), 0o600))
	t.Setenv("CARGOSHIP_BUDGET_STORE", store)
	src := budgetSource(t)
	prefix := fmt.Sprintf("ghostship-2171-corrupt-%d", time.Now().UnixNano())

	var out bytes.Buffer
	c := NewGhostshipCmd()
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	c.SetArgs([]string{"run", src, "s3://" + e.bucket + "/" + prefix,
		"--writer-id", "w-2171", "--once", "--region", testRegion, "--ignore-budget"})
	require.NoError(t, c.Execute(), "--ignore-budget doesn't refuse a store that can't be loaded: %s", out.String())
	assert.NotEmpty(t, e.keys(t, prefix), "the cycle stored the source")
	assert.Contains(t, out.String(), "⚠️  cost tracking skipped: the budget store could not be loaded, so no cycle's cost is recorded")
}
