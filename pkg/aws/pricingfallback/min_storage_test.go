package pricingfallback

import (
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestMinStorageDays: the minimum storage durations S3 bills an early
// deletion against, in the one table (#237) that pkg/aws/costs and the
// accrual ledger read (#1472). STANDARD and INTELLIGENT_TIERING have none.
func TestMinStorageDays(t *testing.T) {
	tests := []struct {
		class config.StorageClass
		want  int
	}{
		{config.StorageClassStandard, 0},
		{config.StorageClassIntelligentTiering, 0},
		{config.StorageClassStandardIA, 30},
		{config.StorageClassOneZoneIA, 30},
		{config.StorageClassGlacierIR, 90},
		{config.StorageClassGlacier, 90},
		{config.StorageClassDeepArchive, 180},
		{"", 0},
	}
	for _, tt := range tests {
		if got := MinStorageDays(tt.class); got != tt.want {
			t.Errorf("MinStorageDays(%q) = %d, want %d", tt.class, got, tt.want)
		}
	}
}
