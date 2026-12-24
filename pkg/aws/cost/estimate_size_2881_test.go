package cost

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestEstimateArchival_RefusesASizeThatIsNoSize pins #2881 where the CLI's
// --size reaches the estimate: -100 GB was priced at -$2.30 of storage a
// month, and NaN and Inf priced as NaN and Inf. A size below zero, NaN or
// Inf is now an error, so the gate and the recorded cost can't take one as
// a price. Zero is a size an empty upload has, and stays priced.
func TestEstimateArchival_RefusesASizeThatIsNoSize(t *testing.T) {
	pm := fallbackPricingManager(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		sizeGB float64
	}{
		{"-100 GB", -100},
		{"the smallest negative", -math.SmallestNonzeroFloat64},
		{"NaN", math.NaN()},
		{"+Inf", math.Inf(1)},
		{"-Inf", math.Inf(-1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := pm.EstimateArchivalCost(ctx, tc.sizeGB, 0, config.StorageClassStandard, "us-east-1")
			require.Error(t, err, "priced: %+v", e)
			assert.Nil(t, e)
			assert.Contains(t, err.Error(), "size")
		})
	}
	t.Run("zero is priced", func(t *testing.T) {
		e, err := pm.EstimateArchivalCost(ctx, 0, 0, config.StorageClassStandard, "us-east-1")
		require.NoError(t, err)
		assert.GreaterOrEqual(t, e.TotalCost, 0.0)
	})
}
