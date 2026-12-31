//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/tui"
)

// #1397: analyze and the dashboard's storage analysis price as estimate does:
// live first, the built-in table second (saying so), net of the config file's
// contract pricing. Both priced every AWS cost at list, from the table, with
// requests and the monitoring fee at flat rates.

// analyzeHome seeds an emulator bucket with small STANDARD and STANDARD_IA
// objects, isolates HOME, and prices from the recorded us-east-1 Price Lists.
// It returns the bucket and the path of the config file, which isn't written.
func analyzeHome(t *testing.T) (bucket, configPath string) {
	t.Helper()
	e := newUploadEmulator(t) // skips without the emulator
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(home, "budgets.json"))
	withEstimatePricing(t, recordedEstimatePricing(t), nil) // reads testdata: before the Chdir
	t.Chdir(t.TempDir())

	body := bytes.Repeat([]byte("cargoship-test analyze "), 2800) // ~64 KB
	for i := range 20 {
		for _, sc := range []s3types.StorageClass{s3types.StorageClassStandard, s3types.StorageClassStandardIa} {
			_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{
				Bucket:       aws.String(e.bucket),
				Key:          aws.String(fmt.Sprintf("data/%s/%02d.bin", sc, i)),
				Body:         bytes.NewReader(body),
				StorageClass: sc,
			})
			require.NoError(t, err)
		}
	}
	return e.bucket, filepath.Join(home, ".cargoship.yaml")
}

// runAnalyzeCmd runs analyze with args and returns its stdout and stderr.
func runAnalyzeCmd(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var errb bytes.Buffer
	stdout = captureStdout(t, func() {
		c := NewAnalyzeCmd()
		c.SetOut(&errb)
		c.SetErr(&errb)
		c.SetArgs(args)
		err = c.Execute()
	})
	return stdout, errb.String(), err
}

// analyzeTotals is the part of analyze --format json these tests compare.
type analyzeTotals struct {
	CurrentCosts struct {
		StorageCost      float64 `json:"storage_cost"`
		RequestCosts     float64 `json:"request_costs"`
		TotalMonthlyCost float64 `json:"total_monthly_cost"`
	} `json:"current_costs"`
	MigrationCost struct {
		TotalCost float64 `json:"total_cost"`
	} `json:"migration_cost"`
}

func analyzeJSON(t *testing.T, bucket string) analyzeTotals {
	t.Helper()
	out, stderr, err := runAnalyzeCmd(t, "s3://"+bucket+"/data", "--region", testRegion, "--format", "json", "--progress=false")
	require.NoError(t, err, stderr)
	var got analyzeTotals
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	return got
}

// TestAnalyze_NetOfTheContract: with a 10% EDP in the config file, every
// figure analyze gives is 90% of its list price: storage, the month's
// requests and the migration's.
func TestAnalyze_NetOfTheContract(t *testing.T) {
	bucket, configPath := analyzeHome(t)
	list := analyzeJSON(t, bucket)
	require.NoError(t, os.WriteFile(configPath, []byte(floored(edpConfig)), 0o600))
	net := analyzeJSON(t, bucket)

	require.Positive(t, list.CurrentCosts.RequestCosts)
	assert.InDelta(t, 0.9*list.CurrentCosts.StorageCost, net.CurrentCosts.StorageCost, 1e-12, "storage")
	assert.InDelta(t, 0.9*list.CurrentCosts.RequestCosts, net.CurrentCosts.RequestCosts, 1e-12, "requests")
	assert.InDelta(t, 0.9*list.CurrentCosts.TotalMonthlyCost, net.CurrentCosts.TotalMonthlyCost, 1e-12, "monthly total")
	assert.InDelta(t, 0.9*list.MigrationCost.TotalCost, net.MigrationCost.TotalCost, 1e-12, "migration")
}

// TestAnalyze_PricesLive: when the Price List answers, analyze takes its
// prices from it and warns about none of them. It priced from the table and
// warned "this command doesn't read live prices".
func TestAnalyze_PricesLive(t *testing.T) {
	bucket, _ := analyzeHome(t)
	_, stderr, err := runAnalyzeCmd(t, "s3://"+bucket+"/data", "--region", testRegion, "--format", "json", "--progress=false")
	require.NoError(t, err)
	assert.NotContains(t, stderr, "priced from CargoShip's built-in table", "every price analyze needs here is in the recorded Price Lists")
}

// TestDashboardAnalyze_NetOfTheContract: the dashboard's storage analysis is
// net of the config file's contract pricing too, and writes nothing on stderr
// (it is a full-screen TUI).
func TestDashboardAnalyze_NetOfTheContract(t *testing.T) {
	bucket, configPath := analyzeHome(t)
	ctx := context.Background()
	analyze := func() float64 {
		t.Helper()
		c := NewDashboardCmd()
		require.NoError(t, c.Flags().Set("region", testRegion))
		var monthly float64
		stderr := captureStderr(t, func() {
			_, an, _, _, err := s3Providers(ctx, c, "s3://"+bucket+"/data")
			require.NoError(t, err)
			res, err := an.Analyze(ctx)
			require.NoError(t, err)
			monthly = res.CurrentMonthly
		})
		assert.Empty(t, strings.TrimSpace(stderr), "the dashboard is a TUI: nothing may go to stderr")
		return monthly
	}
	list := analyze()
	require.NoError(t, os.WriteFile(configPath, []byte(floored(edpConfig)), 0o600))
	net := analyze()
	require.Positive(t, list)
	assert.InDelta(t, 0.9*list, net, 1e-12, "the dashboard's current monthly cost is net of the 10% EDP")
}

// analyzeListNet is the list/net part of analyze --format json.
type analyzeListNet struct {
	CurrentCosts struct {
		TotalMonthlyCost        float64                      `json:"total_monthly_cost"`
		TotalMonthlyCostListNet pricingpkg.Amount            `json:"total_monthly_cost_list_net"`
		RequestCostsListNet     pricingpkg.Amount            `json:"request_costs_list_net"`
		ByStorageClassListNet   map[string]pricingpkg.Amount `json:"by_storage_class_list_net"`
	} `json:"current_costs"`
	MigrationCost struct {
		TotalCostListNet pricingpkg.Amount `json:"total_cost_list_net"`
	} `json:"migration_cost"`
	DiscountsApplied []string                     `json:"discounts_applied"`
	PriceSources     map[string]map[string]string `json:"price_sources"`
	VerifiedOn       string                       `json:"fallback_table_verified_on"`
}

// TestAnalyze_ListNetJSONAndText: the JSON gives each figure at list and net,
// the discount and each price's live source; the text gives the list price
// and savings beside each net figure.
func TestAnalyze_ListNetJSONAndText(t *testing.T) {
	bucket, configPath := analyzeHome(t)
	require.NoError(t, os.WriteFile(configPath, []byte(floored(edpConfig)), 0o600))
	out, stderr, err := runAnalyzeCmd(t, "s3://"+bucket+"/data", "--region", testRegion, "--format", "json", "--progress=false")
	require.NoError(t, err, stderr)
	var got analyzeListNet
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)

	total := got.CurrentCosts.TotalMonthlyCostListNet
	assert.Equal(t, got.CurrentCosts.TotalMonthlyCost, total.NetCost)
	assert.InDelta(t, 0.9*total.ListCost, total.NetCost, 1e-15)
	assert.InDelta(t, total.ListCost-total.NetCost, total.Savings, 1e-15)
	assert.InDelta(t, 0.9*got.CurrentCosts.RequestCostsListNet.ListCost, got.CurrentCosts.RequestCostsListNet.NetCost, 1e-15)
	assert.Len(t, got.CurrentCosts.ByStorageClassListNet, 2)
	assert.Positive(t, got.MigrationCost.TotalCostListNet.Savings)
	assert.Equal(t, []string{"EDP"}, got.DiscountsApplied)
	for component, keys := range map[string][]string{
		"storage":  {"STANDARD", "STANDARD_IA"},
		"requests": {"STANDARD GET", "STANDARD_IA GET", "STANDARD PUT", "STANDARD_IA PUT"},
	} {
		for _, k := range keys {
			assert.Equal(t, "aws_pricing_api", got.PriceSources[component][k], "%s %s", component, k)
		}
	}
	assert.Empty(t, got.VerifiedOn, "every price was live")

	text, stderr, err := runAnalyzeCmd(t, "s3://"+bucket+"/data", "--region", testRegion, "--progress=false")
	require.NoError(t, err, stderr)
	assert.Regexp(t, `Storage Cost:\s+\$\d+\.\d\d net \(list \$\d+\.\d\d, savings \$\d+\.\d\d\)`, text)
	assert.Contains(t, text, "Discounts applied: EDP")
	assert.Contains(t, text, "Prices: live, from the AWS Price List")
}

// TestDashboardAnalyze_ListNetAndPriceNotes: the dashboard's analysis carries
// list and net, the discounts and where its prices came from; with the Price
// List refusing, it notes each price from the table instead of writing to
// stderr.
func TestDashboardAnalyze_ListNetAndPriceNotes(t *testing.T) {
	bucket, configPath := analyzeHome(t)
	require.NoError(t, os.WriteFile(configPath, []byte(floored(edpConfig)), 0o600))
	ctx := context.Background()
	analyze := func() *tui.AnalyzeResult {
		t.Helper()
		c := NewDashboardCmd()
		require.NoError(t, c.Flags().Set("region", testRegion))
		var res *tui.AnalyzeResult
		stderr := captureStderr(t, func() {
			_, an, _, _, err := s3Providers(ctx, c, "s3://"+bucket+"/data")
			require.NoError(t, err)
			res, err = an.Analyze(ctx)
			require.NoError(t, err)
		})
		assert.Empty(t, strings.TrimSpace(stderr), "the dashboard is a TUI: nothing may go to stderr")
		return res
	}

	live := analyze()
	assert.True(t, live.ShowListNet)
	assert.Equal(t, live.CurrentMonthly, live.CurrentMonthlyListNet.NetCost)
	assert.InDelta(t, 0.9*live.CurrentMonthlyListNet.ListCost, live.CurrentMonthly, 1e-15)
	assert.Equal(t, []string{"EDP"}, live.DiscountsApplied)
	assert.Equal(t, "live, from the AWS Price List", live.Prices)
	assert.Empty(t, live.PriceNotes)

	withEstimatePricing(t, &fakeEstimatePricing{err: errors.New("dial tcp: no route to host")}, nil)
	refused := analyze()
	assert.Contains(t, refused.Prices, "CargoShip's built-in table (verified ")
	require.NotEmpty(t, refused.PriceNotes)
	assert.Equal(t, "STANDARD storage: the AWS Price List API couldn't be reached (CargoShip's built-in table)", refused.PriceNotes[0])
	assert.InDelta(t, live.CurrentMonthly, refused.CurrentMonthly, 1e-15, "in us-east-1 the table's prices are the recorded ones")
}
