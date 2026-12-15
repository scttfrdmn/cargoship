package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadConfig_TheExampleKeepsLivePricing pins #2391: the cargoship CLI
// doesn't read use_aws_pricing_api, but this tool, whose --config
// examples/cost-config.yaml is, does, so the example keeps the key rather
// than dropping it as unread. It prices live, from the Price List API, not
// the dated offline fallback. (Since #2395 a --config without the key keeps
// the default, also live: TestLoadConfig_WithoutTheKeyStillPricesLive.)
func TestLoadConfig_TheExampleKeepsLivePricing(t *testing.T) {
	cfg, err := loadConfig(filepath.Join("..", "..", "examples", "cost-config.yaml"))
	require.NoError(t, err)
	assert.True(t, cfg.CostControl.Pricing.UseAWSPricingAPI,
		"cargoship-cost prices examples/cost-config.yaml offline")
}
