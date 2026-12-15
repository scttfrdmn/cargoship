package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetStatus_OneDayOfHistory pins #2331 item 2: budget status said
// "History: since 2026-12-14 (1 days)" on a project's first day.
func TestBudgetStatus_OneDayOfHistory(t *testing.T) {
	unparseableConfigHome(t, "")
	out, err := runRootAll(t, "budget", "set", "lab", "--volume", "50")
	require.NoError(t, err, out)
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "up-x",
		[]cost.ClassUsage{{StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 1 << 20, StoredBytes: 1 << 20, Objects: 1, Location: "s3://b/p"}},
		"us-east-1", "up-x", "lab", nil))

	out, err = runRootAll(t, "budget", "status", "lab")
	require.NoError(t, err, out)
	assert.Regexp(t, `History: since \d{4}-\d{2}-\d{2} \(1 day\)\.`, out)
	assert.NotContains(t, out, "1 days")
}

// TestBudgetSet_LogsThePeriodAsTyped pins #2331 item 3: `budget set P
// --period fixed --start … --end …` logged period=custom, the name a fixed
// window is stored under, which --period refuses.
func TestBudgetSet_LogsThePeriodAsTyped(t *testing.T) {
	unparseableConfigHome(t, "")
	out, err := runRootAll(t, "budget", "set", "lab", "--cost", "100",
		"--period", "fixed", "--start", "2026-12-01", "--end", "2026-12-31")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Project budget updated")
	assert.Contains(t, out, "period=fixed")
	assert.NotContains(t, out, "period=custom")
}

// TestHistoryLine: "1 day", and "N days" for any other count (#2331).
func TestHistoryLine(t *testing.T) {
	for days, want := range map[int]string{1: "(1 day).", 2: "(2 days).", 30: "(30 days)."} {
		assert.Contains(t, historyLine("2026-12-14", days), "History: since 2026-12-14 "+want, "%d", days)
	}
}
