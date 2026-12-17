package lifecycle

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// ratePricer prices each class's storage at its own list and net.
type ratePricer map[config.StorageClass]pricing.Rate

func (p ratePricer) StorageRate(_ context.Context, class config.StorageClass) pricing.Rate {
	return p[class]
}

// TestEstimateSavingsOf_BoundsWhatTheObjectsCost pins #2469 in the manager.
// The last class was priced by the GB alone: 10 GB stored as a million
// objects in DEEP_ARCHIVE pays 40 KB of overhead on each, 38 GB, and S3
// keeps those under 128 KB in STANDARD under the bucket's default transition
// minimum. The estimate is the most the objects can cost, the larger of every
// object moved and as many as the bytes fill at 128 KiB left in STANDARD,
// each at list and net.
func TestEstimateSavingsOf_BoundsWhatTheObjectsCost(t *testing.T) {
	to := PolicyTemplate{ID: "t", Rules: []LifecycleRule{{ID: "r", Status: "Enabled",
		Transitions: []Transition{{Days: 180, StorageClass: string(config.StorageClassDeepArchive)}}}}}
	const sizeGB, objects = 10.0, 1_000_000
	const kib = 1.0 / (1 << 20) // in GB
	// The two bills at a price f in DEEP_ARCHIVE and s in STANDARD.
	allMoved := func(f, s float64) float64 { return sizeGB*f + objects*(32*kib*f+8*kib*s) }
	someStay := func(f, s float64) float64 {
		stay := math.Min(sizeGB, objects*128*kib)
		rest := objects - stay/(128*kib)
		return (sizeGB-stay)*f + stay*s + rest*(32*kib*f+8*kib*s)
	}

	t.Run("at the table's prices", func(t *testing.T) {
		f := pricingfallback.StoragePrice(config.StorageClassDeepArchive)
		s := pricingfallback.StoragePrice(config.StorageClassStandard)
		est, err := NewManager(&MockS3Client{}, "b").EstimateSavingsOf(context.Background(), to, sizeGB, objects)
		require.NoError(t, err)
		most := math.Max(allMoved(f, s), someStay(f, s))
		assert.True(t, est.OptimizedAtMost)
		assert.InDelta(t, most, est.OptimizedMonthlyCost, 1e-9)
		assert.Greater(t, est.OptimizedMonthlyCost, est.CurrentMonthlyCost, "a million tiny objects cost more there")
		assert.InDelta(t, sizeGB*s-most, est.MonthlySavings, 1e-9)
	})

	t.Run("each of list and net at its most", func(t *testing.T) {
		// At list, the objects left in STANDARD cost the most; net of an
		// override that makes STANDARD nearly free, every object moved does.
		p := ratePricer{
			config.StorageClassDeepArchive: {List: 0.00099, Net: 0.00099},
			config.StorageClassStandard:    {List: 0.023, Net: 0.0001},
		}
		est, err := NewManager(&MockS3Client{}, "b").WithPricer(p).EstimateSavingsOf(context.Background(), to, sizeGB, objects)
		require.NoError(t, err)
		require.Greater(t, someStay(0.00099, 0.023), allMoved(0.00099, 0.023))
		require.Greater(t, allMoved(0.00099, 0.0001), someStay(0.00099, 0.0001))
		assert.InDelta(t, someStay(0.00099, 0.023), est.OptimizedMonthly.ListCost, 1e-9)
		assert.InDelta(t, allMoved(0.00099, 0.0001), est.OptimizedMonthly.NetCost, 1e-9)
	})

	t.Run("objects not known", func(t *testing.T) {
		est, err := NewManager(&MockS3Client{}, "b").EstimateSavings(context.Background(), to, sizeGB)
		require.NoError(t, err)
		assert.False(t, est.OptimizedAtMost)
		assert.InDelta(t, sizeGB*pricingfallback.StoragePrice(config.StorageClassDeepArchive), est.OptimizedMonthlyCost, 1e-12)
	})
}
