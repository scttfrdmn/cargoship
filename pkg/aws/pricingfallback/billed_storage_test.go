package pricingfallback

import (
	"math"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestBilledStorageGB: GLACIER and DEEP_ARCHIVE add 40 KB to every object, 32
// KB at the class's price and 8 KB at STANDARD's, whatever its size (#1445);
// the 128 KB classes bill small objects at 128 KB; the others bill the size.
func TestBilledStorageGB(t *testing.T) {
	const objects = 1000
	gb := func(kb float64) float64 { return objects * kb / (1024 * 1024) }
	tests := []struct {
		class        config.StorageClass
		objKB        float64
		wantClass    float64
		wantStandard float64
	}{
		{config.StorageClassStandard, 4, gb(4), 0},
		{config.StorageClassIntelligentTiering, 4, gb(4), 0},
		{config.StorageClassStandardIA, 4, gb(128), 0},
		{config.StorageClassStandardIA, 256, gb(256), 0},
		{config.StorageClassOneZoneIA, 4, gb(128), 0},
		{config.StorageClassGlacierIR, 4, gb(128), 0},
		{config.StorageClassGlacier, 4, gb(4 + 32), gb(8)},
		{config.StorageClassGlacier, 1024, gb(1024 + 32), gb(8)},
		{config.StorageClassDeepArchive, 4, gb(4 + 32), gb(8)},
		{config.StorageClassDeepArchive, 1024, gb(1024 + 32), gb(8)},
	}
	seen := map[config.StorageClass]bool{}
	for _, tt := range tests {
		seen[tt.class] = true
	}
	if len(seen) != len(allClasses()) {
		t.Fatalf("cases cover %d classes, the table models %d", len(seen), len(allClasses()))
	}
	near := func(a, b float64) bool { return math.Abs(a-b) <= 1e-15 }
	for _, tt := range tests {
		got := BilledStorageGB(tt.class, objects, gb(tt.objKB), tt.objKB)
		if !near(got.ClassGB, tt.wantClass) || !near(got.StandardGB, tt.wantStandard) {
			t.Errorf("%s, %v KB objects: %+v, want {ClassGB:%v StandardGB:%v}", tt.class, tt.objKB, got, tt.wantClass, tt.wantStandard)
		}
	}
	if got := BilledStorageGB(config.StorageClassDeepArchive, 0, 0, 0); got != (BilledStorage{}) {
		t.Errorf("no objects: %+v, want nothing billed", got)
	}
}
