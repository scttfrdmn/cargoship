package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// writeConfig is a --config file holding doc, in a test's temp dir.
func writeConfig(t *testing.T, doc string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cost.yaml")
	require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))
	return path
}

// TestLoadConfig_KeepsTheDefaultsAFileLeavesOut pins #2395: loadConfig
// decoded a --config file into a zero AWSConfig, so a key the file didn't
// set lost its default with no word. A file without use_aws_pricing_api
// priced every estimate from the built-in table, where no --config priced
// live; one without require_approval_over asked approval for any cost over
// $0, not $500; one without currency left every report's currency empty.
// A key the file leaves out now keeps DefaultAWSConfig's value.
func TestLoadConfig_KeepsTheDefaultsAFileLeavesOut(t *testing.T) {
	for name, tc := range map[string]struct {
		doc  string
		want func(c *cargoconfig.AWSConfig)
	}{
		"only a profile": {
			doc:  "profile: lab\n",
			want: func(c *cargoconfig.AWSConfig) { c.Profile = "lab" },
		},
		"an empty cost_control": {
			doc:  "cost_control: {}\n",
			want: func(*cargoconfig.AWSConfig) {},
		},
		"only contract pricing": {
			doc: "cost_control:\n  pricing:\n    discounts: [{name: EDP, percent: 8}]\n",
			want: func(c *cargoconfig.AWSConfig) {
				c.CostControl.Pricing.Discounts = []cargoconfig.Discount{{Name: "EDP", Percent: 8}}
			},
		},
		"a budget, but no threshold or approval limit": {
			doc:  "cost_control:\n  max_monthly_budget: 1000\n",
			want: func(c *cargoconfig.AWSConfig) { c.CostControl.MaxMonthlyBudget = 1000 },
		},
		"a bucket, no s3 tuning": {
			doc:  "s3:\n  bucket: archive\n",
			want: func(c *cargoconfig.AWSConfig) { c.S3.Bucket = "archive" },
		},
		"reporting turned on, nothing else in it": {
			doc:  "cost_control:\n  reporting:\n    enabled: true\n",
			want: func(c *cargoconfig.AWSConfig) { c.CostControl.Reporting.Enabled = true },
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := loadConfig(writeConfig(t, tc.doc))
			require.NoError(t, err)
			want := cargoconfig.DefaultAWSConfig()
			tc.want(want)
			assert.Equal(t, want, got)
		})
	}
}

// TestLoadConfig_WithoutTheKeyStillPricesLive: a --config file that doesn't
// set use_aws_pricing_api prices as no --config does, from the live Price
// List API (#2395).
func TestLoadConfig_WithoutTheKeyStillPricesLive(t *testing.T) {
	got, err := loadConfig(writeConfig(t, "cost_control:\n  pricing:\n    currency: USD\n"))
	require.NoError(t, err)
	require.True(t, cargoconfig.DefaultAWSConfig().CostControl.Pricing.UseAWSPricingAPI,
		"the test assumes the default prices live")
	assert.True(t, got.CostControl.Pricing.UseAWSPricingAPI, "a --config without use_aws_pricing_api prices offline")
}

// TestLoadConfig_AZeroTheFileSetsStillWins: decoding over the defaults
// doesn't make a key the file sets to false or 0 unsettable.
func TestLoadConfig_AZeroTheFileSetsStillWins(t *testing.T) {
	got, err := loadConfig(writeConfig(t, `cost_control:
  alert_threshold: 0
  auto_optimize: false
  require_approval_over: 0
  pricing:
    use_aws_pricing_api: false
  reporting:
    detailed_breakdown: false
`))
	require.NoError(t, err)
	cc := got.CostControl
	assert.False(t, cc.Pricing.UseAWSPricingAPI)
	assert.Zero(t, cc.AlertThreshold)
	assert.False(t, cc.AutoOptimize)
	assert.Zero(t, cc.RequireApprovalOver)
	assert.False(t, cc.Reporting.DetailedBreakdown)
	assert.Equal(t, "USD", cc.Pricing.Currency, "a key the file leaves out keeps its default beside the ones it sets")
}
