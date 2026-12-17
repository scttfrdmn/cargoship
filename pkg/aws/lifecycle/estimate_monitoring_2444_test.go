package lifecycle

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestEstimateSavingsOf_ChargesTheMonitoringFee pins #2444: a template whose
// last transition is to INTELLIGENT_TIERING is charged the class's
// monitoring fee on the objects the size is stored as, no more than it holds
// at 128 KB each; another class, or objects not known, isn't.
func TestEstimateSavingsOf_ChargesTheMonitoringFee(t *testing.T) {
	to := func(class config.StorageClass) PolicyTemplate {
		return PolicyTemplate{ID: "t", Rules: []LifecycleRule{{ID: "r", Status: "Enabled",
			Transitions: []Transition{{Days: 30, StorageClass: string(class)}}}}}
	}
	const sizeGB = 100.0 // 819,200 objects of 128 KiB
	storage := sizeGB * pricingfallback.StoragePrice(config.StorageClassIntelligentTiering)
	fee := func(n float64) float64 { return n * pricingfallback.IntelligentTieringMonitoringFee / 1000 }
	m := NewManager(&MockS3Client{}, "test-bucket")
	for _, tc := range []struct {
		name      string
		class     config.StorageClass
		objects   int64
		monitored int64
	}{
		{"each object", config.StorageClassIntelligentTiering, 1024, 1024},
		{"no more than the size holds", config.StorageClassIntelligentTiering, 1_000_000, 819_200},
		{"objects not known", config.StorageClassIntelligentTiering, 0, 0},
		{"another class", config.StorageClassStandardIA, 1024, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			est, err := m.EstimateSavingsOf(context.Background(), to(tc.class), sizeGB, tc.objects)
			require.NoError(t, err)
			assert.Equal(t, tc.monitored, est.MonitoredObjects)
			assert.InDelta(t, fee(float64(tc.monitored)), est.Monitoring.NetCost, 1e-12)
			sizeBilled := sizeGB
			if tc.class == config.StorageClassStandardIA {
				// #2469: the most the 1,024 objects can cost, each billed
				// at least 128 KiB.
				sizeBilled += 1024 * 128.0 / (1 << 20)
			}
			assert.InDelta(t, sizeBilled*pricingfallback.StoragePrice(tc.class)+fee(float64(tc.monitored)),
				est.OptimizedMonthlyCost, 1e-9, "the fee is in the class's month")
		})
	}

	// A pricer that prices the fee, net of its contract, prices it.
	contract := pricing.NewContract(&config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 10}}})
	est, err := NewManager(&MockS3Client{}, "test-bucket").WithPricer(monitoringPricer{contractPricer{contract}}).
		EstimateSavingsOf(context.Background(), to(config.StorageClassIntelligentTiering), sizeGB, 1024)
	require.NoError(t, err)
	assert.InDelta(t, fee(1024), est.Monitoring.ListCost, 1e-12)
	assert.InDelta(t, 0.9*fee(1024), est.Monitoring.NetCost, 1e-12)
	assert.InDelta(t, 0.9*(storage+fee(1024)), est.OptimizedMonthlyCost, 1e-9)
}

// monitoringPricer is contractPricer that prices the monitoring fee too.
type monitoringPricer struct{ contractPricer }

func (p monitoringPricer) MonitoringAmount(class config.StorageClass, monitored int64) pricing.Amount {
	list := pricingfallback.MonitoringCostOf(class, monitored)
	return pricing.NewAmount(list, 0.9*list)
}
