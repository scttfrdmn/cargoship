package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestLoadConfig_TheExample: examples/cost-config.yaml is in the contract
// pricing shape (#1391), and loads.
func TestLoadConfig_TheExample(t *testing.T) {
	cfg, err := loadConfig(filepath.Join("..", "..", "examples", "cost-config.yaml"))
	require.NoError(t, err)
	p := cfg.CostControl.Pricing
	require.Len(t, p.Discounts, 2)
	assert.Equal(t, cargoconfig.Discount{Name: "EDP", Percent: 8}, p.Discounts[0])
	assert.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassGlacier, cargoconfig.StorageClassDeepArchive}, p.Discounts[1].StorageClasses)
	rate, ok := p.PriceOverrides[cargoconfig.StorageClassDeepArchive].Rate(cargoconfig.OverrideStoragePerGBMonth)
	assert.True(t, ok)
	assert.Equal(t, 0.0008, rate)
}

// TestLoadConfig_OldDiscountKeysRefused: the replaced discount keys are an
// error, not silently ignored, and so is a discount Validate refuses.
func TestLoadConfig_OldDiscountKeysRefused(t *testing.T) {
	for doc, want := range map[string]string{
		"cost_control:\n  pricing:\n    global_discount: 0.15\n":                                  "global_discount",
		"cost_control:\n  pricing:\n    reserved_instance_discounts: {}\n":                        "reserved_instance_discounts",
		"cost_control:\n  pricing:\n    enterprise_discount: {enabled: true}\n":                   "enterprise_discount",
		"cost_control:\n  pricing:\n    discounts: [{name: EDP, percent: 100}]\n":                 "percent must be at least 0 and below 100",
		"cost_control:\n  pricing:\n    price_overrides: {GLACIER: {storage_per_gb_month: -1}}\n": "must be a price of 0 or more",
	} {
		path := filepath.Join(t.TempDir(), "c.yaml")
		require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))
		_, err := loadConfig(path)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: loadConfig = %v, want an error naming %q", doc, err, want)
		}
	}
}
