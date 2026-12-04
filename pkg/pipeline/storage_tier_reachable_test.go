package pipeline

import (
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// TestStorageTierSelector_ReachableClasses: the classes the budget gate prices
// an --auto-tier upload at (#1443), every tier SelectTier can pick, under
// --tier-max.
func TestStorageTierSelector_ReachableClasses(t *testing.T) {
	all := []types.StorageClass{types.StorageClassStandard, types.StorageClassStandardIa,
		types.StorageClassGlacier, types.StorageClassDeepArchive}
	on := func(maxTier types.StorageClass) StorageTierSelector {
		return StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard, MaxTier: maxTier,
			HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true}
	}
	for _, tt := range []struct {
		name string
		sel  StorageTierSelector
		want []types.StorageClass
	}{
		{"off", StorageTierSelector{DefaultClass: types.StorageClassStandard}, all[:1]},
		{"on", on(""), all},
		{"tier-max GLACIER", on(types.StorageClassGlacier), all[:3]},
		{"tier-max STANDARD_IA", on(types.StorageClassStandardIa), all[:2]},
		{"tier-max STANDARD", on(types.StorageClassStandard), all[:1]},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.sel.ReachableClasses()
			if !slices.Equal(got, tt.want) {
				t.Fatalf("ReachableClasses() = %v, want %v", got, tt.want)
			}
			// Every class SelectTier picks is one of them.
			for days := 0; days <= 400; days += 10 {
				if tier := tt.sel.SelectTier(time.Now().AddDate(0, 0, -days), time.Time{}); !slices.Contains(got, tier) {
					t.Errorf("SelectTier picked %s at %d days, not one of %v", tier, days, got)
				}
			}
		})
	}
}
