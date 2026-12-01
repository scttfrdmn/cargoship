package cmd

import (
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGlobalBudgetStatus_TextShowsVolumeCeiling pins #1211: `budget status
// --global` printed the cost budget only, so a global volume ceiling (which the
// gate enforces, and the JSON output reports since #1079) was invisible in the
// text output.
func TestGlobalBudgetStatus_TextShowsVolumeCeiling(t *testing.T) {
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	run := func(args ...string) string {
		t.Helper()
		var err error
		out := captureStdout(t, func() {
			b := NewBudgetCmd()
			b.SetOut(io.Discard)
			b.SetErr(io.Discard)
			b.SetArgs(args)
			err = b.Execute()
		})
		require.NoError(t, err)
		return out
	}

	out := run("status", "--global")
	assert.Contains(t, out, "No global volume ceiling set (unlimited)")

	run("set", "--global", "--volume", "5")
	out = run("status", "--global")
	assert.Contains(t, out, "=== Volume Ceiling ===")
	assert.Contains(t, out, "Maximum Volume:    5.00 GB")
	assert.Contains(t, out, "Current Volume:    0.00 GB")
	assert.Contains(t, out, "No global cost budget set (unlimited)")
}
