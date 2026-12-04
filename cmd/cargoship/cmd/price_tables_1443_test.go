package cmd

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestCostEstimate_NoInventedCompressionSavings pins #1443: `cost estimate`
// prices --size as given, uncompressed, then printed it as "compressed at
// 22%" and invented an "Estimated Compression Savings" block from Total/0.22.
// Compression isn't modelled (#995), and the JSON had none of it.
func TestCostEstimate_NoInventedCompressionSavings(t *testing.T) {
	unparseableConfigHome(t, "aws:\n  region: us-east-1\n")

	text, err := runRootOut(t, "cost", "estimate", "--size", "100GB", "--storage-class", "STANDARD", "--region", "us-east-1")
	require.NoError(t, err)
	assert.Contains(t, text, "Size:             100.00 GB\n", "the size is priced as given")
	for _, invented := range []string{"compressed at 22%", "Compression Savings", "Uncompressed Cost", "Monthly Savings"} {
		assert.NotContains(t, text, invented, "compression isn't modelled, so the estimate can't claim a saving from it")
	}
}

// TestUploadHelp_ArchivePricesAreTheTables pins #1443: the --tier-strategy
// help gave GLACIER at $0.004/GB-month, a price of its own. It is the one
// table's now (#237), $0.0036 as the recorded Price List has it.
func TestUploadHelp_ArchivePricesAreTheTables(t *testing.T) {
	usage := NewUploadCmd().Flags().Lookup("tier-strategy").Usage
	usd := func(p float64) string { return "$" + strconv.FormatFloat(p, 'f', -1, 64) }

	assert.Contains(t, usage, "GLACIER: 90-day minimum storage ("+usd(pricingfallback.StoragePrice(cargoconfig.StorageClassGlacier))+
		"/GB-month, "+usd(pricingfallback.GlacierRetrievalPerGBStandard)+"/GB retrieval")
	assert.Contains(t, usage, "DEEP_ARCHIVE: 180-day minimum ("+usd(pricingfallback.StoragePrice(cargoconfig.StorageClassDeepArchive))+
		"/GB-month, "+usd(pricingfallback.DeepArchiveRetrievalPerGBStandard)+"/GB retrieval")
	assert.NotContains(t, usage, "$0.004/GB-month", "GLACIER is $0.0036 in the recorded Price List")
}
