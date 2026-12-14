package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// TestMakeHeader_PlainOffATerminal pins #2217 item 1: makeHeader wrapped
// every title in ANSI bold, so info and cost wrote the escapes into a file
// or a pipe, NO_COLOR or not. A test's stdout is no terminal, so the title
// is plain; boldHeader is what a terminal gets.
func TestMakeHeader_PlainOffATerminal(t *testing.T) {
	assert.Equal(t, "Upload Information", makeHeader("Upload Information"), "stdout isn't a terminal")
	t.Setenv("NO_COLOR", "1")
	assert.False(t, boldHeaders(), "NO_COLOR is set")
	assert.Equal(t, "Upload Information", makeHeader("Upload Information"))
	assert.Equal(t, "\033[1mUpload Information\033[0m", boldHeader("Upload Information", true))
	assert.Equal(t, "Upload Information", boldHeader("Upload Information", false))
}

// TestParseUploadPath_NamesTheReservedID pins #2217 item 2: an upload ID of
// "uploads", the marker, was refused as "upload ID cannot be empty". The
// error now names the reserved ID.
func TestParseUploadPath_NamesTheReservedID(t *testing.T) {
	for _, path := range []string{"p/uploads/uploads", "uploads/uploads", "team/uploads/uploads/"} {
		_, _, err := parseUploadPath(path)
		require.Error(t, err, path)
		assert.Contains(t, err.Error(), `"uploads" is reserved`, path)
		assert.NotContains(t, err.Error(), "cannot be empty", path)
	}
	_, _, err := parseUploadPath("p/uploads//")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upload ID cannot be empty", "an empty ID is still said to be empty")
}

// TestWindowAccrued_ATinyAccrualIsntZero pins #2217 item 4: budget status
// showed an accrual of about $0.00002 as "$0.0000 accrued", as if nothing
// had accrued. It now says "< $0.0001"; nothing accrued is still $0.00.
func TestWindowAccrued_ATinyAccrualIsntZero(t *testing.T) {
	w := &cost.BudgetWindowStatus{}
	tiny := windowAccrued(w, &pricingpkg.Amount{NetCost: 2e-5, ListCost: 2e-5})
	assert.Equal(t, "< $0.0001 accrued so far", tiny)
	assert.Equal(t, "$0.0012 accrued so far", windowAccrued(w, &pricingpkg.Amount{NetCost: 0.0012, ListCost: 0.0012}))
	assert.Equal(t, "$0.00 accrued so far", windowAccrued(w, &pricingpkg.Amount{}))
	assert.False(t, strings.Contains(tiny, "$0.0000 accrued"), tiny)
}

// TestConfigValidate_ListsOnlyTheKeysTheFileSets pins #2217 item 5: config
// --validate listed a "(not read)" line for every upload, metrics, logging
// and cargohold key, defaults the file never set included. It now lists the
// keys the file sets, and a section the file sets none of says so.
func TestConfigValidate_ListsOnlyTheKeysTheFileSets(t *testing.T) {
	configHome(t, "aws:\n  region: eu-west-2\nmetrics:\n  enabled: true\n")
	out, err := runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)
	checks, _, _ := strings.Cut(out, "Validation Summary:")
	assert.Contains(t, checks, "Enabled: true (not read)", "metrics.enabled is set")
	for _, unset := range []string{"Max Concurrency:", "Adaptive Sizing:", "Shard Count:", "Shard Strategy:",
		"Compression Level:", "Level:", "Namespace:"} {
		assert.NotContains(t, checks, unset, "a key the file doesn't set is listed")
	}
	assert.Equal(t, 3, strings.Count(checks, "None set (no command reads these keys)"), checks)

	configHome(t, "cargohold:\n  shard_count: 12\nlogging:\n  level: debug\n")
	out, err = runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)
	checks, _, _ = strings.Cut(out, "Validation Summary:")
	assert.Contains(t, checks, "Shard Count: 12 (not read)")
	assert.Contains(t, checks, "Level: debug (not read)")
	for _, unset := range []string{"Shard Strategy:", "Compression Level:", "Enabled:"} {
		assert.NotContains(t, checks, unset, "a key the file doesn't set is listed")
	}
	assert.Equal(t, 2, strings.Count(checks, "None set (no command reads these keys)"), checks)
}
