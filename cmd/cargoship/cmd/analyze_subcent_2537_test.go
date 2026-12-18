package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAnalyzeTable_GivesASavingUnderACent pins #2537 for analyze's table. A
// saving under half a cent printed "$0.00", as if nothing were saved:
// Monthly Savings beside its own reduction, and the Savings Breakdown's
// lines. It reads "under $0.01", as an increase under a cent does, and
// under a bound, where the saving is the least it can be, a least under a
// cent is "at least a fraction of a cent".
func TestAnalyzeTable_GivesASavingUnderACent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bounded bool
		want    []string
	}{
		{"to the nearest", false, []string{
			"Monthly Savings:  under $0.01 (0.4% reduction)",
			"   Monitoring fees:      under $0.01/month\n",
			"   Minimum size penalty: under $0.01/month\n",
			"   Request costs:        under $0.01/month\n",
		}},
		{"a bound", true, []string{
			"Monthly Savings:  at least a fraction of a cent (at least 0.4% reduction)",
			"   Monitoring fees:      at least a fraction of a cent/month\n",
			"   Minimum size penalty: at least a fraction of a cent/month\n",
			"   Request costs:        at least a fraction of a cent/month\n",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := analysis2488(0, 0, 1, 0.996)
			a.Savings.MonitoringFeeSavings, a.Savings.MinimumSizeSavings, a.Savings.RequestCostSavings = 0.002, 0.0015, 0.0005
			if tc.bounded {
				a.CurrentCosts.PerObjectAtLeast = true
			}
			var buf bytes.Buffer
			require.NoError(t, outputAnalysisTable(&buf, a, true, false))
			out := buf.String()
			for _, want := range tc.want {
				assert.Contains(t, out, want)
			}
			assert.NotContains(t, out, "$0.00/month")
			assert.NotContains(t, lineOf(t, out, "Monthly Savings"), "$0.00")
		})
	}
}
