//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestCostUpload_PricesTheStoredClass pins #1443: `cost upload` priced every
// upload as STANDARD at $0.023 a GB-month, a price of its own, whatever class
// its objects are in. It reads each object's class and prices it from the one
// table (#237), each object at least the class's minimum billable size.
func TestCostUpload_PricesTheStoredClass(t *testing.T) {
	home := unparseableConfigHome(t, "aws:\n  region: "+testRegion+"\n")
	e := newUploadEmulator(t) // after: it points AWS at the emulator
	files := map[string]string{
		"a.txt": "cargoship-test cost upload a",
		"b.txt": "cargoship-test cost upload bb",
		"c.txt": "cargoship-test cost upload ccc",
	}
	src := writeSourceTree(t, files)
	_, err := e.upload(t, src, "costed", "--storage-class", "DEEP_ARCHIVE")
	require.NoError(t, err)
	keys := e.keys(t, "costed")
	id := uploadIDFromKeys(t, "costed", keys)

	var stored int64
	for _, body := range files {
		stored += int64(len(body))
	}
	const gib = 1 << 30
	class := cargoconfig.StorageClassDeepArchive
	// #1445: S3 adds 40 KB to every DEEP_ARCHIVE object, 32 KB at the class's
	// price and 8 KB at STANDARD's; it was priced as a 40 KB minimum.
	const objects, kbPerGB = 3, 1 << 20
	list := (float64(stored)/gib+objects*32.0/kbPerGB)*pricingfallback.StoragePrice(class) +
		objects*8.0/kbPerGB*pricingfallback.StoragePrice(cargoconfig.StorageClassStandard)

	out, err := runRootOut(t, "cost", "upload", "--bucket", e.bucket, "--prefix", "costed", "--upload-id", id, "--region", testRegion, "--json")
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.InDelta(t, list, got["monthly_cost"], 1e-12,
		"three DEEP_ARCHIVE objects, each with S3's 40 KB overhead: 32 KB at DEEP_ARCHIVE's price, 8 KB at STANDARD's")
	assert.InDelta(t, float64(stored)/gib, got["stored_gb_by_class"].(map[string]any)["DEEP_ARCHIVE"], 1e-15)
	assert.Equal(t, pricingfallback.SourceTable, got["price_sources"].(map[string]any)["storage"].(map[string]any)["DEEP_ARCHIVE"])

	// Net of the config file's contract pricing, as the budgets are.
	require.NoError(t, os.WriteFile(home, []byte("aws:\n  region: "+testRegion+"\n"+edpConfig), 0o600))
	out, err = runRootOut(t, "cost", "upload", "--bucket", e.bucket, "--prefix", "costed", "--upload-id", id, "--region", testRegion, "--json")
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.InDelta(t, 0.9*list, got["monthly_cost"], 1e-12)
	assert.InDelta(t, list, got["monthly_cost_list_net"].(map[string]any)["list_cost"], 1e-12)
	assert.Equal(t, []any{"EDP"}, got["discounts_applied"])

	text, err := runRootOut(t, "cost", "upload", "--bucket", e.bucket, "--prefix", "costed", "--upload-id", id, "--region", testRegion)
	require.NoError(t, err)
	assert.Contains(t, text, "DEEP_ARCHIVE:        3 object(s)")
	assert.NotContains(t, text, "STANDARD)", "the comparison is with the price as stored, not STANDARD's")
}

// TestUpload_AutoTierGateIsTheWorstCase pins #1443: with --auto-tier the
// budget gate priced the upload as STANDARD, the --storage-class default,
// though the chunks can go to any class the tier selector reaches. Which one
// each lands in isn't known until it is uploaded, so the gate prices the
// dearest. Here that is DEEP_ARCHIVE's PUTs: 1,000 small files stored
// directly are 1,000 objects, at $0.05 per 1,000 against STANDARD's $0.005.
func TestUpload_AutoTierGateIsTheWorstCase(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
	const n = 1000
	src := smallFilesTree(t, n)

	for _, tc := range []struct {
		name, budget string
		args         []string
		worst        cargoconfig.StorageClass
	}{
		// STANDARD's estimate is about $0.0052; DEEP_ARCHIVE's about $0.05.
		{"every tier", "0.02", []string{"--yes"}, cargoconfig.StorageClassDeepArchive},
		// --tier-max caps the classes: STANDARD_IA's 128 KB minimum and
		// $0.01 PUTs are about $0.0115.
		{"tier-max STANDARD_IA", "0.01", []string{"--tier-max", "STANDARD_IA"}, cargoconfig.StorageClassStandardIA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := "autotier-" + string(tc.worst)
			runBudgetCmd(t, "set", project, "--cost", tc.budget)
			prefix := "autotier-gate-" + string(tc.worst)
			var out bytes.Buffer
			c := NewUploadCmd()
			c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix,
				"--region", testRegion, "--quiet", "--auto-tier", "--project", project}, tc.args...))
			c.SetOut(&out)
			c.SetErr(&out)
			c.SilenceUsage = true
			err := c.Execute()

			var over *cost.BudgetExceededError
			require.True(t, errors.As(err, &over), "the gate must price --auto-tier at its dearest class, got %v\n%s", err, out.String())
			assert.InDelta(t, smallObjectsCost(n, tc.worst), over.AdditionalCost, 1e-9,
				"the estimate for %d direct objects of 10 KB in %s", n, tc.worst)
			assert.Empty(t, e.keys(t, prefix), "nothing may be written over the budget")
		})
	}
}
