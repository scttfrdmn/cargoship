package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// runRootSplit runs the root command with args and returns what it printed on
// stdout and on stderr, the price-fallback warnings included, and its error.
func runRootSplit(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	restore := pricingfallback.SetWarningOutput(&errOut)
	defer restore()
	captured := captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			root := NewRootCmd(&out)
			root.SetArgs(args)
			root.SetOut(&out)
			root.SetErr(&errOut)
			err = root.Execute()
		})
	})
	return stdout + out.String(), captured + errOut.String(), err
}

// TestUploadNextSteps_SuggestDeepVerify pins #1449: upload's "Next steps"
// suggested plain verify, which checks the manifest, not the data. verify
// --deep reads the data.
func TestUploadNextSteps_SuggestDeepVerify(t *testing.T) {
	steps := uploadNextSteps("my-bucket", "archives", "20260721-a1b2c3")
	require.NotEmpty(t, steps)
	assert.Equal(t, "cargoship verify s3://my-bucket/archives/uploads/20260721-a1b2c3 --deep", steps[0].command)
}

// TestEstimate_ReportsNoUnmeasuredNetwork pins #1449: estimate printed
// "Network Condition: poor" and "Confidence Level: 0%" having measured
// nothing, and --bandwidth's help said 0 auto-detects, which nothing does.
// The condition is shown only for a --bandwidth given, and the duration says
// what it assumes.
func TestEstimate_ReportsNoUnmeasuredNetwork(t *testing.T) {
	configHome(t, "") // a fake endpoint, so nothing reaches AWS
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), bytes.Repeat([]byte("cargoship-test estimate\n"), 100), 0o600))

	out, _, err := runRootSplit(t, "estimate", src, "--offline-pricing")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Network Condition", "nothing was measured:\n%s", out)
	assert.NotContains(t, out, "Confidence Level")
	assert.Contains(t, out, "assumes 5 MB/s")

	out, _, err = runRootSplit(t, "estimate", src, "--offline-pricing", "--format", "json")
	require.NoError(t, err, out)
	var doc struct {
		UploadOptimization struct {
			NetworkCondition string `json:"network_condition"`
		} `json:"upload_optimization"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &doc), out)
	assert.Equal(t, "not measured", doc.UploadOptimization.NetworkCondition)

	out, _, err = runRootSplit(t, "estimate", src, "--offline-pricing", "--bandwidth", "50")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Network Condition: excellent (from --bandwidth)")

	f := NewEstimateCmd().Flags().Lookup("bandwidth")
	require.NotNil(t, f)
	assert.NotContains(t, f.Usage, "auto-detect")
}

// TestCostUpload_TakesTheUploadURL pins #1449: cost upload took only
// --bucket/--upload-id, not the s3://…/uploads/<id> URL every other command
// takes, and its --prefix defaulted to "cargoship", a prefix upload never
// picks, so an upload made with no prefix wasn't found without --prefix "".
func TestCostUpload_TakesTheUploadURL(t *testing.T) {
	manifestPaths := func(fake *recordingS3) []string {
		var out []string
		for _, r := range fake.seen() {
			if r.method == "GET" {
				out = append(out, r.path)
			}
		}
		return out
	}
	t.Run("the URL", func(t *testing.T) {
		fake := configHome(t, "")
		out, _, err := runRootSplit(t, "cost", "upload", "s3://b/p/uploads/20261203-cargoshiptest", "--json")
		require.Error(t, err, "the fake endpoint refuses every read")
		assert.NotEqual(t, ExitUsage, ExitCode(err), "the URL was refused: %v\n%s", err, out)
		require.NotEmpty(t, manifestPaths(fake))
		for _, p := range manifestPaths(fake) {
			assert.Contains(t, p, "p/uploads/20261203-cargoshiptest/")
		}
	})
	t.Run("no --prefix is the bucket root", func(t *testing.T) {
		fake := configHome(t, "")
		_, _, err := runRootSplit(t, "cost", "upload", "--bucket", "b", "--upload-id", "20261203-cargoshiptest", "--json")
		require.Error(t, err)
		require.NotEmpty(t, manifestPaths(fake))
		for _, p := range manifestPaths(fake) {
			assert.NotContains(t, p, "cargoship/uploads/", "the default prefix must be the one upload uses")
		}
	})
	t.Run("neither", func(t *testing.T) {
		configHome(t, "")
		_, _, err := runRootSplit(t, "cost", "upload")
		require.Error(t, err)
		assert.Equal(t, ExitUsage, ExitCode(err))
	})
}

// TestBenchmarkCompare_AppliesContractPricing pins #1449: cost
// benchmark-compare priced at list, whatever cost_control.pricing said. With
// a 50% discount its costs were unchanged, while cost estimate's halved.
func TestBenchmarkCompare_AppliesContractPricing(t *testing.T) {
	args := []string{"cost", "benchmark-compare", "--size-gb", "100", "--files", "10000", "--tool", "cargoship"}
	monthly := func(t *testing.T, yaml string) float64 {
		t.Helper()
		configHome(t, yaml)
		out, stderr, err := runRootSplit(t, args...)
		require.NoError(t, err, out+stderr)
		assert.Contains(t, stderr, "priced from CargoShip's built-in table", "a table price is announced")
		var c struct {
			StorageCostMonthly float64 `json:"storage_cost_monthly"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &c), out)
		require.Positive(t, c.StorageCostMonthly)
		return c.StorageCostMonthly
	}
	list := monthly(t, "")
	net := monthly(t, "cost_control:\n  pricing:\n    discounts:\n      - name: EDP\n        percent: 50\n")
	assert.InDelta(t, list/2, net, 1e-9, "a 50%% discount halves the storage cost (list %v, got %v)", list, net)
}
