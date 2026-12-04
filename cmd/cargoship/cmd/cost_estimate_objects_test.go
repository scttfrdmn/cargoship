package cmd

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestCostEstimate_Objects pins #1528: `cost estimate --size` priced every
// upload as objects of 100 MB, so 10 GB of INTELLIGENT_TIERING in 10,000
// files paid 103 objects' monitoring fee. --objects gives the count, and the
// estimate says which it priced.
func TestCostEstimate_Objects(t *testing.T) {
	unparseableConfigHome(t, "aws:\n  region: us-east-1\n")
	args := []string{"cost", "estimate", "--size", "10GB", "--storage-class", "INTELLIGENT_TIERING", "--region", "us-east-1"}

	out, err := runRootOut(t, append(args, "--objects", "10000", "--json")...)
	require.NoError(t, err)
	var est cost.CostEstimate
	require.NoError(t, json.Unmarshal([]byte(out), &est), out)
	assert.Equal(t, int64(10000), est.Objects)
	assert.False(t, est.ObjectsAssumed)
	assert.InDelta(t, 10*pricingfallback.IntelligentTieringMonitoringFee, est.MonitoringCostListNet.ListCost, 1e-12,
		"10,000 objects' monitoring fee")

	text, err := runRootOut(t, append(args, "--objects", "10000")...)
	require.NoError(t, err)
	assert.Contains(t, text, "Objects:          10000\n")

	out, err = runRootOut(t, append(args, "--json")...)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &est), out)
	assert.Equal(t, cost.AssumedObjects(10), est.Objects)
	assert.True(t, est.ObjectsAssumed)

	text, err = runRootOut(t, args...)
	require.NoError(t, err)
	assert.Contains(t, text, "Objects:          103 (assumed: one per 100 MiB; give --objects)\n")

	_, err = runRootOut(t, append(args, "--objects", "-1")...)
	require.Error(t, err)
	assert.Equal(t, 2, ExitCode(err))
}
