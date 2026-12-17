package cmd

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// transitionBound2469 is, worked apart from the code under test, the most S3
// bills a month for objects objects of size gb GB moved from STANDARD to
// class, at the table's prices, their sizes not known (#2469). Over the
// price of its bytes in class, each object moved pays at most what an empty
// one does, the class's minimum and overhead, and each left in STANDARD, as
// one under 128 KB is under the bucket's all_storage_classes_128K (S3's
// default), its bytes at STANDARD's price less the class's. The sum is most
// either with every object moved or with as many as the bytes fill at
// 128 KiB left in STANDARD.
func transitionBound2469(class config.StorageClass, objects int64, gb float64) float64 {
	rate, standard := pricingfallback.StoragePrice(class), pricingfallback.StoragePrice(config.StorageClassStandard)
	const kib = 1024.0 / (1 << 30) // a KiB in GB
	empty := 0.0                   // what a moved empty object pays, at class's price and STANDARD's
	emptyStandard := 0.0
	switch class {
	case config.StorageClassGlacier, config.StorageClassDeepArchive:
		empty, emptyStandard = 32*kib*rate, 8*kib*standard
	case config.StorageClassStandardIA, config.StorageClassOneZoneIA, config.StorageClassGlacierIR:
		empty = 128 * kib * rate
	}
	n := float64(objects)
	allMoved := gb*rate + n*(empty+emptyStandard)
	staying := math.Min(gb, n*128*kib)
	rest := n - staying/(128*kib)
	someStay := (gb-staying)*rate + staying*standard + rest*(empty+emptyStandard)
	return math.Max(allMoved, someStay)
}

// TestLifecycleEstimateSize_BoundsWhatEachObjectCosts pins #2469's fourth
// item. The estimate priced a template's last class at its price per GB
// alone: no 40 KB of overhead on each GLACIER or DEEP_ARCHIVE object, and no
// object under 128 KB left in STANDARD, which the bucket's transition
// minimum decides. 10 GB stored as a million objects was estimated to save
// 96% in DEEP_ARCHIVE; it can cost more than STANDARD. The estimate is now
// the most the objects can cost, on the count --estimate-objects gives,
// which any template takes now, and the savings the least.
func TestLifecycleEstimateSize_BoundsWhatEachObjectCosts(t *testing.T) {
	unparseableConfigHome(t, "aws:\n  region: us-east-1\n")
	withLifecycleAWS(t, readOnlyLifecycleBucket{t: t}, "us-east-1")
	now := 10 * pricingfallback.StoragePrice(config.StorageClassStandard)
	for _, tc := range []struct {
		template string
		class    config.StorageClass
	}{
		{"archive-optimization", config.StorageClassDeepArchive},
		{"fast-access", config.StorageClassGlacier},
	} {
		t.Run(tc.template, func(t *testing.T) {
			out, errOut, err := runLifecycleCmd(t, "--bucket", "b", "--prefix", "backup", "--template", tc.template,
				"--estimate-size", "10", "--estimate-objects", "1000000")
			require.NoError(t, err, "stdout:\n%s\nstderr:\n%s", out, errOut)
			after := transitionBound2469(tc.class, 1000000, 10)
			require.Greater(t, after, 10*pricingfallback.StoragePrice(tc.class)*1.5, "the objects' own costs are most of it")
			assert.Contains(t, out, fmt.Sprintf("After the last transition, in %s: at most $%.2f/month, on 1000000 objects\n",
				tc.class, after))
			assert.Contains(t, out, "all_storage_classes_128K")
			assert.Contains(t, out, "varies_by_storage_class")
			assert.Contains(t, out, fmt.Sprintf("Monthly savings: at least $%.2f (", now-after))
		})
	}
}
