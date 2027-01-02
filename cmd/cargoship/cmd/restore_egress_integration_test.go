//go:build integration

package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// #1391 PR 4: restore's retrieval estimate is net of the contract pricing,
// and the dry run gives the egress of the restored data, waived under GDEW.

// contractRestoreHome isolates HOME with config text, points AWS at a Glacier
// proxy in front of the emulator, and returns the archive's S3 URL and file.
func contractRestoreHome(t *testing.T, config string) (s3URL, filePath string) {
	t.Helper()
	withRestorePricing(t, recordedEstimatePricing(t))
	s3URL, filePath = seedFrozenArchive(t)
	proxy := newGlacierProxy(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	if config != "" {
		require.NoError(t, os.WriteFile(filepath.Join(home, ".cargoship.yaml"), []byte(floored(config)), 0o600))
	}
	return s3URL, filePath
}

// runRestoreCmd runs restore with args and returns what it printed on stdout.
func runRestoreCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() {
		c := NewRestoreCmd()
		c.SetOut(os.Stderr)
		c.SetErr(os.Stderr)
		c.SetArgs(args)
		err = c.Execute()
	})
	return out, err
}

const overrideAndGDEW = "cost_control:\n  pricing:\n    price_overrides:\n      GLACIER:\n        retrieval_per_gb: 0.001\n" +
	"    egress_waiver:\n      program: gdew\n"

// TestRestoreDryRun_NetRetrievalAndGDEWEgress: the JSON gives the retrieval
// at list and net and the egress waived under GDEW.
func TestRestoreDryRun_NetRetrievalAndGDEWEgress(t *testing.T) {
	s3URL, filePath := contractRestoreHome(t, overrideAndGDEW)
	out, err := runRestoreCmd(t, s3URL, t.TempDir(), "--region", testRegion, "--file", filePath, "--dry-run", "--json")
	require.NoError(t, err)
	var got struct {
		Bytes           float64           `json:"bytes"`
		RetrievalUSD    float64           `json:"retrieval_cost_usd"`
		RetrievalListNe pricingpkg.Amount `json:"retrieval_cost_list_net"`
		EgressUSD       *float64          `json:"egress_cost_usd"`
		Egress          struct {
			pricingpkg.Amount
			ListPricePerGB float64 `json:"list_price_per_gb"`
			PriceSource    string  `json:"price_source"`
			Waiver         string  `json:"waiver"`
			WaiverPercent  float64 `json:"waiver_percent"`
			Assumes        string  `json:"assumes"`
		} `json:"egress"`
		Discounts []string `json:"discounts_applied"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	gb := got.Bytes / (1024 * 1024 * 1024)
	// #1442: and the chunk's restore request, $0.05 per 1,000, which the
	// per-GB override doesn't replace.
	const request = 0.05 / 1000
	assert.InDelta(t, gb*0.001+request, got.RetrievalUSD, 1e-15, "the retrieval_per_gb override, and the request")
	assert.InDelta(t, gb*0.01+request, got.RetrievalListNe.ListCost, 1e-15, "GLACIER's list standard retrieval, and the request")
	assert.Equal(t, []string{"cost_control.pricing.price_overrides.GLACIER.retrieval_per_gb"}, got.Discounts)

	require.NotNil(t, got.EgressUSD)
	assert.Zero(t, *got.EgressUSD)
	assert.InDelta(t, 0.09, got.Egress.ListPricePerGB, 1e-12)
	assert.InDelta(t, gb*0.09, got.Egress.ListCost, 1e-15)
	assert.Zero(t, got.Egress.NetCost)
	assert.Equal(t, "aws_pricing_api", got.Egress.PriceSource)
	assert.Equal(t, pricingpkg.GDEWLabel, got.Egress.Waiver)
	assert.Equal(t, 100.0, got.Egress.WaiverPercent)
	assert.Contains(t, got.Egress.Assumes, "leaves AWS")

	text, err := runRestoreCmd(t, s3URL, t.TempDir(), "--region", testRegion, "--file", filePath, "--dry-run")
	require.NoError(t, err)
	for _, want := range []string{
		"Retrieval cost:    $0.0001 USD net (list $0.0001, savings $0.0000) (Standard tier)",
		"Data transfer out: $0.0000 USD net (list $0.0002, savings $0.0002), waived under GDEW (applied at the payer account; credit expected next month)",
		"if the data leaves AWS for the internet; to EC2 in " + testRegion + " it transfers nothing billable",
	} {
		assert.Contains(t, text, want)
	}
}

// TestRestoreDryRun_NoContract: list prices, and the egress line still says
// what it assumes.
func TestRestoreDryRun_NoContract(t *testing.T) {
	s3URL, filePath := contractRestoreHome(t, "")
	text, err := runRestoreCmd(t, s3URL, t.TempDir(), "--region", testRegion, "--file", filePath, "--dry-run")
	require.NoError(t, err)
	assert.Contains(t, text, "Data transfer out: $0.0002 USD\n")
	assert.NotContains(t, text, "GDEW")
	assert.NotContains(t, text, "savings")
}

// TestRestore_MaxRestoreCostIsNet: --max-restore-cost caps the net retrieval
// cost: one that the list price would break lets the dry run through under
// the override, and stops it without.
func TestRestore_MaxRestoreCostIsNet(t *testing.T) {
	for _, tt := range []struct {
		name, config string
		refused      bool
	}{
		{"override", overrideAndGDEW, false},
		{"list", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s3URL, filePath := contractRestoreHome(t, tt.config)
			// The 2.3 MB chunk: $0.0000214 at list, $0.0000021 net, and its
			// restore request, $0.00005 either way (#1442): $0.0000714 at list,
			// $0.0000521 net.
			_, err := runRestoreCmd(t, s3URL, t.TempDir(), "--region", testRegion, "--file", filePath, "--dry-run",
				"--max-restore-cost", "0.00006")
			assert.Equal(t, tt.refused, err != nil && strings.Contains(err.Error(), "exceeds --max-restore-cost"), "%v", err)
		})
	}
}
