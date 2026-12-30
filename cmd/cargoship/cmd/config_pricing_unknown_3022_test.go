package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUnknownPricingKey_StopsEveryCommand_3022 pins #3022: a discount's
// storage_class, misspelled storage_classes, was dropped, so the discount
// applied to every class and the budget gate let through an upload it would
// refuse. The commands that price, and the budget gate's, now stop with exit
// 2, naming the key.
func TestUnknownPricingKey_StopsEveryCommand_3022(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 3022\n"), 0o600))
	for _, args := range [][]string{
		{"budget", "status", "p7"},
		{"estimate", src},
		{"cost", "estimate", "--size", "1GB"},
		{"upload", src, "s3://b/p", "--project", "p7", "--quiet"},
	} {
		t.Run(args[0]+" "+filepath.Base(args[1]), func(t *testing.T) {
			path := unparseableConfigHome(t, "cost_control:\n  pricing:\n    discounts:\n"+
				"      - {name: ppa, percent: 50, storage_class: [GLACIER]}\n")
			out, err := runRoot(t, args...)
			require.Error(t, err, "%v ran with a discount key nothing reads:\n%s", args, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), path)
			assert.Contains(t, err.Error(), "cost_control.pricing.discounts[0].storage_class (line 4) is not a key CargoShip reads")
		})
	}
}

// TestCostControlWarning_NamesTheKeys_3022: each run's warning of the
// cost_control keys nothing reads names them (#3022). It named none, so a
// key was said of only as "cost_control ... is not read". #3048: a
// misspelled one is refused now; these are keys cargoship-cost reads.
func TestCostControlWarning_NamesTheKeys_3022(t *testing.T) {
	unparseableConfigHome(t, "cost_control:\n  auto_optimize: true\n  pricing:\n    currency: USD\n")
	var b strings.Builder
	warnUnreadConfigKeys(&b, userSettings())
	assert.Contains(t, b.String(), "sets cost_control.auto_optimize, cost_control.pricing.currency: cost_control in the config file is not read")
}
