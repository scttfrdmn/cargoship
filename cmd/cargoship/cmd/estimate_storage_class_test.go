package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// runEstimateCmd runs `estimate DIR ARGS...` and returns what it printed.
func runEstimateCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	body := strings.Repeat("cargoship-test estimate storage class ", 30_000) // ~1 MiB
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.dat"), []byte(body), 0o600))
	var err error
	out := captureStdout(t, func() {
		c := NewEstimateCmd()
		c.SetArgs(append([]string{dir, "--show-parallel=false", "--show-upload-optimization=false"}, args...))
		c.SetOut(os.Stderr)
		c.SetErr(os.Stderr)
		c.SilenceUsage = true
		err = c.Execute()
	})
	return out, err
}

// TestEstimate_StorageClassDrivesHeadline pins #995: the headline monthly cost
// was the cheapest of four classes whatever --storage-class said, so four runs
// with four classes printed identical totals. It must be the given class's
// price, and a class spelled with "-" or in lower case means the same class.
func TestEstimate_StorageClassDrivesHeadline(t *testing.T) {
	for flag, class := range map[string]string{
		"STANDARD":     "STANDARD",
		"standard-ia":  "STANDARD_IA",
		"GLACIER":      "GLACIER",
		"GLACIER_IR":   "GLACIER_IR",
		"deep-archive": "DEEP_ARCHIVE",
	} {
		t.Run(flag, func(t *testing.T) {
			out, err := runEstimateCmd(t, "--format", "json", "--storage-class", flag)
			require.NoError(t, err)
			var got struct {
				Estimate struct {
					TotalMonthlyCost float64 `json:"total_monthly_cost"`
					TotalSizeGB      float64 `json:"total_size_gb"`
				} `json:"cost_estimate"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &got), out)
			require.Positive(t, got.Estimate.TotalSizeGB)
			want := got.Estimate.TotalSizeGB * pricingfallback.StoragePrice(config.StorageClass(class))
			assert.InEpsilon(t, want, got.Estimate.TotalMonthlyCost, 1e-9,
				"--storage-class %s: the headline must be priced as %s", flag, class)
		})
	}
}

// TestPricingFallback_GlacierIRIsModelled pins #995: GLACIER_IR fell through to
// the STANDARD default ($0.023/GB-month), about 5.75x too high.
func TestPricingFallback_GlacierIRIsModelled(t *testing.T) {
	assert.InDelta(t, 0.004, pricingfallback.StoragePrice(config.StorageClass("GLACIER_IR")), 1e-12)
	assert.InDelta(t, 0.02, pricingfallback.PutRequestPrice(config.StorageClass("GLACIER_IR")), 1e-12)
}

// TestEstimate_UnknownStorageClassIsUsage pins #995: an unknown class was priced
// at the STANDARD default without a word. It is a usage error (exit 2).
func TestEstimate_UnknownStorageClassIsUsage(t *testing.T) {
	for _, flag := range []string{"BOGUS", "glacier-flexible", "REDUCED_REDUNDANCY"} {
		t.Run(flag, func(t *testing.T) {
			_, err := runEstimateCmd(t, "--storage-class", flag)
			require.Error(t, err, "--storage-class %s was accepted", flag)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		})
	}
}

// TestEstimate_SaysItIsUncompressed pins #995: the estimate prices the
// uncompressed size, and the table didn't say so.
func TestEstimate_SaysItIsUncompressed(t *testing.T) {
	out, err := runEstimateCmd(t, "--storage-class", "GLACIER")
	require.NoError(t, err)
	assert.Contains(t, out, "uncompressed")
	assert.Contains(t, out, "GLACIER")
}
