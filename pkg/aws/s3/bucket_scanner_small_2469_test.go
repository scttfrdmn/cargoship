package s3

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestBucketScanner_CountsEachClassesSmallObjects: a scan counts, of each
// storage class, the objects under 128 KiB and their bytes, which analyze
// bills by (#2469), and a sample's counts scale with the rest.
func TestBucketScanner_CountsEachClassesSmallObjects(t *testing.T) {
	bs := NewBucketScanner(nil, &BucketScanConfig{})
	for _, o := range []struct {
		class types.ObjectStorageClass
		size  int64
	}{
		{types.ObjectStorageClassStandardIa, 1024},
		{types.ObjectStorageClassStandardIa, pricingfallback.SmallObjectBytes - 1},
		{types.ObjectStorageClassStandardIa, pricingfallback.SmallObjectBytes},
		{types.ObjectStorageClassIntelligentTiering, 10},
		{types.ObjectStorageClassIntelligentTiering, 1 << 20},
		{types.ObjectStorageClassStandard, 1 << 30},
	} {
		bs.processObject(types.Object{Key: aws.String("k"), Size: aws.Int64(o.size), StorageClass: o.class})
	}
	want := map[types.ObjectStorageClass]pricingfallback.SmallObjects{
		types.ObjectStorageClassStandardIa:         {Objects: 2, Bytes: 1024 + pricingfallback.SmallObjectBytes - 1},
		types.ObjectStorageClassIntelligentTiering: {Objects: 1, Bytes: 10},
		types.ObjectStorageClassStandard:           {},
	}
	for class, w := range want {
		got, ok := bs.objectStats.SmallObjectsOf(class)
		if !ok || got != w {
			t.Errorf("%s: small objects %+v (counted %v), want %+v", class, got, ok, w)
		}
	}

	bs.objectStats.ObjectCount = 6
	bs.extrapolateStats(60)
	if got, _ := bs.objectStats.SmallObjectsOf(types.ObjectStorageClassStandardIa); got.Objects != 20 || got.Bytes != 10*(1024+pricingfallback.SmallObjectBytes-1) {
		t.Errorf("a sample of 6 of 60: STANDARD_IA's small objects %+v, want ten times the sample's", got)
	}

	if _, ok := (&BucketStats{}).SmallObjectsOf(types.ObjectStorageClassStandardIa); ok {
		t.Error("stats that weren't scanned say they counted the small objects")
	}
}
