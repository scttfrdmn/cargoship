package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// regionEnv sets the SDK chain's region sources for the test: AWS_REGION
// (envRegion, "" for none), no AWS_DEFAULT_REGION, and a shared config file
// whose profile "lab" is in ca-central-1.
func regionEnv(t *testing.T, envRegion string) {
	t.Helper()
	t.Setenv("AWS_REGION", envRegion)
	t.Setenv("AWS_DEFAULT_REGION", "")
	shared := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(shared, []byte("[profile lab]\nregion = ca-central-1\n"), 0o600))
	t.Setenv("AWS_CONFIG_FILE", shared)
}

// configFileOf is a --config file holding doc, in a test's temp dir.
func configFileOf(t *testing.T, doc string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cost.yaml")
	require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))
	return path
}

// setupWith is setupRun with the flags given, "" for a flag not given, and
// what it wrote on stderr.
func setupWith(t *testing.T, config, region, profile, class string) (*runSetup, string) {
	t.Helper()
	for name, v := range map[string]string{"config": config, "region": region, "aws-profile": profile, "storage-class": class} {
		if v == "" {
			v = flag.Lookup(name).DefValue // as when it isn't given
		}
		setFlag(t, name, v)
	}
	var stderr bytes.Buffer
	run, _, err := setupRun(context.Background(), &stderr)
	require.NoError(t, err)
	return run, stderr.String()
}

// offlineManager is a cost manager that prices from the built-in table, so
// no test reaches the Price List API.
func offlineManager(t *testing.T) *cost.Manager {
	t.Helper()
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	m, err := cost.NewManager(&cargoconfig.CostControlConfig{Pricing: cargoconfig.PricingConfig{Currency: "USD", PricingCacheDuration: "24h"}},
		aws.Config{}, nil)
	require.NoError(t, err)
	return m
}

// TestSetupRun_TheFileRegionPricesEstimatesAndPricing pins #2400: --region
// defaulted to us-east-1 and always won, so with region: eu-west-1 in the
// --config file and no --region, -command estimate and -command pricing
// gave us-east-1 prices with no word. The file's region is used.
func TestSetupRun_TheFileRegionPricesEstimatesAndPricing(t *testing.T) {
	regionEnv(t, "")
	run, _ := setupWith(t, configFileOf(t, "region: eu-west-1\n"), "", "", "")
	require.Equal(t, "eu-west-1", run.region)
	assert.Equal(t, "eu-west-1", run.aws.Region, "the AWS config isn't in the file's region")

	m := offlineManager(t)
	setFlag(t, "size", "1GB")
	setFlag(t, "format", "json")
	var est cost.CostEstimate
	out := stdoutOf(t, func() { require.NoError(t, handleEstimate(context.Background(), m, run.region, run.storageClass, nil)) })
	require.NoError(t, json.Unmarshal(out, &est), string(out))
	assert.Contains(t, est.Breakdown.RegionBreakdown, "eu-west-1", "the estimate isn't of the file's region")
	assert.NotContains(t, est.Breakdown.RegionBreakdown, "us-east-1")

	var pricing map[string]any
	out = stdoutOf(t, func() { require.NoError(t, handlePricing(context.Background(), m, run.region, nil)) })
	require.NoError(t, json.Unmarshal(out, &pricing), string(out))
	assert.Equal(t, "eu-west-1", pricing["region"], "the pricing isn't of the file's region")
}

// TestSetupRun_RegionOrder: the region is --region, else the --config file's
// region, else the SDK chain (AWS_REGION, then the profile's region), else
// us-east-1 (#2400). Before, it was --region's us-east-1 in every case but
// the first.
func TestSetupRun_RegionOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		doc, flag, env, profile string
		noConfig                bool
		want                    string
	}{
		"the flag beats the file and the environment": {doc: "region: eu-west-1\n", flag: "ap-south-1", env: "us-west-2", want: "ap-south-1"},
		"the file beats the environment":              {doc: "region: eu-west-1\n", env: "us-west-2", want: "eu-west-1"},
		"the environment, for a file without one":     {doc: "profile: \"\"\n", env: "us-west-2", want: "us-west-2"},
		"the environment, with no --config":           {noConfig: true, env: "us-west-2", want: "us-west-2"},
		"the profile's region":                        {doc: "profile: \"\"\n", profile: "lab", want: "ca-central-1"},
		"us-east-1 when nothing names one":            {doc: "profile: \"\"\n", want: "us-east-1"},
		"us-east-1 with no --config":                  {noConfig: true, want: "us-east-1"},
	} {
		t.Run(name, func(t *testing.T) {
			regionEnv(t, tc.env)
			config := ""
			if !tc.noConfig {
				config = configFileOf(t, tc.doc)
			}
			run, _ := setupWith(t, config, tc.flag, tc.profile, "")
			assert.Equal(t, tc.want, run.region)
			assert.Equal(t, tc.want, run.aws.Region)
		})
	}
}

// TestSetupRun_StorageClass: an estimate prices --storage-class, else the
// --config file's s3.storage_class, else STANDARD (#2400). Before, the
// flag's STANDARD always won, and s3.storage_class had no effect.
func TestSetupRun_StorageClass(t *testing.T) {
	regionEnv(t, "")
	for name, tc := range map[string]struct {
		doc, flag string
		noConfig  bool
		want      string
	}{
		"the file's class":                 {doc: "s3:\n  storage_class: GLACIER\n", want: "GLACIER"},
		"the flag beats the file":          {doc: "s3:\n  storage_class: GLACIER\n", flag: "STANDARD_IA", want: "STANDARD_IA"},
		"STANDARD for a file without one":  {doc: "region: eu-west-1\n", want: "STANDARD"},
		"STANDARD with no --config":        {noConfig: true, want: "STANDARD"},
		"the flag, with no --config":       {noConfig: true, flag: "DEEP_ARCHIVE", want: "DEEP_ARCHIVE"},
		"the file's, with no s3 otherwise": {doc: "s3:\n  storage_class: INTELLIGENT_TIERING\n", want: "INTELLIGENT_TIERING"},
	} {
		t.Run(name, func(t *testing.T) {
			config := ""
			if !tc.noConfig {
				config = configFileOf(t, tc.doc)
			}
			run, _ := setupWith(t, config, "", "", tc.flag)
			assert.Equal(t, tc.want, run.storageClass)
		})
	}
}

// TestSetupRun_NamesEachUnreadKey pins #2400: cargoship-cost passes only
// cost_control to the cost manager and doesn't upload, so the s3 keys other
// than storage_class and use_transfer_acceleration had no effect, and
// cost_control.auto_optimize is read nowhere. Each is named on stderr; a
// key it reads isn't.
func TestSetupRun_NamesEachUnreadKey(t *testing.T) {
	regionEnv(t, "")
	for _, tc := range []struct {
		key, doc string
	}{
		{"s3.bucket", "s3:\n  bucket: archive\n"},
		{"s3.multipart_threshold", "s3:\n  multipart_threshold: 104857600\n"},
		{"s3.multipart_chunk_size", "s3:\n  multipart_chunk_size: 10485760\n"},
		{"s3.concurrency", "s3:\n  concurrency: 8\n"},
		{"s3.kms_key_id", "s3:\n  kms_key_id: alias/archive\n"},
		{"s3.http_transport", "s3:\n  http_transport: {}\n"},
		{"cost_control.auto_optimize", "cost_control:\n  auto_optimize: true\n"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			path := configFileOf(t, tc.doc)
			_, stderr := setupWith(t, path, "", "", "")
			assert.Contains(t, stderr, "doesn't read")
			assert.Contains(t, stderr, tc.key)
			assert.Contains(t, stderr, path)
		})
	}
	for _, doc := range []string{
		"region: eu-west-1\n",
		"s3:\n  storage_class: GLACIER\n  use_transfer_acceleration: false\n",
		"cost_control:\n  max_monthly_budget: 100\n  pricing:\n    use_aws_pricing_api: false\n",
	} {
		_, stderr := setupWith(t, configFileOf(t, doc), "", "", "")
		assert.Empty(t, stderr, "a file of keys it reads: %q", doc)
	}
}

// TestSetupRun_TheExampleNamesNoUnreadKey: examples/cost-config.yaml sets
// only keys cargoship-cost reads, so running it with the example warns of
// none (#2400).
func TestSetupRun_TheExampleNamesNoUnreadKey(t *testing.T) {
	regionEnv(t, "")
	_, stderr := setupWith(t, filepath.Join("..", "..", "examples", "cost-config.yaml"), "", "lab", "") // its profile, production, isn't in the test's shared config
	assert.Empty(t, stderr)
}

// TestSetupRun_NamesEachUnreadCostControlKey pins the #2400 audit of
// cost_control: each of these keys has no reader any of cargoship-cost's
// commands (estimate, report, budget, pricing, validate) reaches, or, for
// require_approval_over, only -command validate's range check. Each is named
// on stderr, by its full path.
func TestSetupRun_NamesEachUnreadCostControlKey(t *testing.T) {
	regionEnv(t, "")
	for _, tc := range []struct {
		key, doc string
	}{
		{"cost_control.require_approval_over", "cost_control:\n  require_approval_over: 1000\n"},
		{"cost_control.require_live_pricing", "cost_control:\n  require_live_pricing: true\n"},
		{"cost_control.project_budgets", "cost_control:\n  project_budgets:\n    lab:\n      max_budget: 100\n"},
		{"cost_control.global_budget", "cost_control:\n  global_budget:\n    max_budget: 1000\n"},
		{"cost_control.upload_history_location", "cost_control:\n  upload_history_location: \"1\"\n"},
		{"cost_control.reporting.enabled", "cost_control:\n  reporting:\n    enabled: true\n"},
		{"cost_control.reporting.frequency", "cost_control:\n  reporting:\n    frequency: weekly\n"},
		{"cost_control.reporting.email_recipients", "cost_control:\n  reporting:\n    email_recipients: [ops@example.com]\n"},
		{"cost_control.reporting.detailed_breakdown", "cost_control:\n  reporting:\n    detailed_breakdown: true\n"},
		{"cost_control.reporting.export_format", "cost_control:\n  reporting:\n    export_format: csv\n"},
		{"cost_control.reporting.report_bucket", "cost_control:\n  reporting:\n    report_bucket: reports\n"},
		{"cost_control.pricing.egress_waiver", "cost_control:\n  pricing:\n    egress_waiver:\n      program: gdew\n"},
		{"cost_control.pricing.price_overrides.GLACIER.retrieval_per_gb",
			"cost_control:\n  pricing:\n    price_overrides:\n      GLACIER:\n        retrieval_per_gb: 0.008\n"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			_, stderr := setupWith(t, configFileOf(t, tc.doc), "", "", "")
			assert.Contains(t, stderr, "doesn't read")
			assert.Contains(t, stderr, tc.key+"\n", "not named, or not by its full path")
		})
	}
}

// TestSetupRun_DoesntNameACostControlKeyItReads: a file of every
// cost_control key some command reads warns of nothing (#2400). The budget
// keys are -command budget's, and the pricing keys -command estimate's and
// -command pricing's: a config file serves every command.
func TestSetupRun_DoesntNameACostControlKeyItReads(t *testing.T) {
	regionEnv(t, "")
	_, stderr := setupWith(t, configFileOf(t, `cost_control:
  max_monthly_budget: 5000
  alert_threshold: 0.8
  active_budget_period_index: 0
  budget_periods:
    - type: monthly
      max_budget: 1000
      max_volume_gb: 500
      alert_threshold: 0.8
      volume_alert_threshold: 0.75
      grant_name: lab
      enable_rollover: false
  pricing:
    use_aws_pricing_api: false
    currency: USD
    pricing_cache_duration: 12h
    discounts:
      - name: EDP
        percent: 8
        storage_classes: [GLACIER]
        components: [storage]
    price_overrides:
      GLACIER:
        storage_per_gb_month: 0.003
        put_per_1000: 0.03
        get_per_1000: 0.0004
      INTELLIGENT_TIERING:
        monitoring_per_1000_objects: 0.002
`), "", "", "")
	assert.Empty(t, stderr)
}
