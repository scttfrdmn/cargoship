package cmd

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestCostEstimate_JSONBillsNoMinimumWhereNoneIsBilled pins #2556's second
// gate where it shows: `cost estimate --json`'s minimum_size_penalty, the
// storage billed beyond the data's size, was the rounding of a product on
// arm64, which fused it into a subtraction, where S3 bills nothing beyond
// the size and amd64 gives 0.
func TestCostEstimate_JSONBillsNoMinimumWhereNoneIsBilled(t *testing.T) {
	const offlineEDP = "aws:\n  region: us-east-1\ncost_control:\n  pricing:\n    use_aws_pricing_api: false\n" +
		"    discounts:\n      - name: EDP\n        percent: 10\n"
	for _, tc := range []struct{ name, config, size, class string }{
		{"10 GB in STANDARD", offlineConfig, "10GB", "STANDARD"},
		{"3 TB in INTELLIGENT_TIERING", offlineConfig, "3TB", "INTELLIGENT_TIERING"},
		{"10 GB in STANDARD_IA under a contract", offlineEDP, "10GB", "STANDARD_IA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unparseableConfigHome(t, tc.config)
			out, err := runRootOut(t, "cost", "estimate", "--size", tc.size, "--objects", "10",
				"--storage-class", tc.class, "--region", "us-east-1", "--json")
			require.NoError(t, err)
			var e cost.CostEstimate
			require.NoError(t, json.Unmarshal([]byte(out), &e), out)
			penalty, ok := e.Breakdown.StorageBreakdown["minimum_size_penalty"]
			require.True(t, ok, out)
			assert.Zero(t, penalty, "10 objects are each over any minimum")
		})
	}
}
