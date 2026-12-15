package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadConfig_TheExampleKeepsLivePricing pins #2391: the cargoship CLI
// doesn't read use_aws_pricing_api, but this tool, whose --config
// examples/cost-config.yaml is, does. A config it loads starts from zero,
// so an example without the key would price every estimate from the dated
// offline fallback, with no live Price List API call. The example sets it.
func TestLoadConfig_TheExampleKeepsLivePricing(t *testing.T) {
	cfg, err := loadConfig(filepath.Join("..", "..", "examples", "cost-config.yaml"))
	require.NoError(t, err)
	assert.True(t, cfg.CostControl.Pricing.UseAWSPricingAPI,
		"examples/cost-config.yaml doesn't set use_aws_pricing_api: true, so cargoship-cost prices it offline")
}
