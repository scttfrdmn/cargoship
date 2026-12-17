package pricingfallback

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// distributions2469 are sets of object sizes whose per-object charges differ
// from their average size's: each tiny, each just under 128 KB, a mix, each
// large, and others between.
func distributions2469() map[string][]int64 {
	repeat := func(n int, size int64) []int64 { return slices.Repeat([]int64{size}, n) }
	return map[string][]int64{
		"all empty":                 repeat(1000, 0),
		"all tiny":                  repeat(1000, 1),
		"all just under 128 KB":     repeat(1000, SmallObjectBytes-1),
		"all at 64 KB":              repeat(1000, 64<<10),
		"mixed":                     append(repeat(1000, 4<<10), repeat(10, 10<<20)...),
		"one large, the rest empty": append(repeat(999, 0), 1<<30),
		"all large":                 repeat(100, 1<<20),
		"all exactly 128 KB":        repeat(1000, SmallObjectBytes),
		"one object":                {3 << 20},
	}
}

func total2469(sizes []int64) (n, b int64) {
	for _, s := range sizes {
		b += s
	}
	return int64(len(sizes)), b
}

// TestBoundsHoldTheExactCharges2469: for each distribution, the bounds a
// total gives hold what S3 bills the objects: the 128 KB minimum's addition
// between the average's (low) and ShortfallAtMost (high), and the monitored
// objects between MonitoredAtLeast and MonitoredAtMost.
func TestBoundsHoldTheExactCharges2469(t *testing.T) {
	for name, sizes := range distributions2469() {
		t.Run(name, func(t *testing.T) {
			n, b := total2469(sizes)
			exact := SmallObjectsOf(sizes...).Shortfall()
			sizeGB := float64(b) / (1 << 30)
			low := ChargedSizeGB(config.StorageClassStandardIA, int(n), sizeGB, float64(b)/float64(n)/1024) - sizeGB
			assert.LessOrEqual(t, low*(1<<30), float64(exact)+1e-3, "the average's minimum is a lower bound")
			assert.GreaterOrEqual(t, ShortfallAtMost(n, b), exact, "ShortfallAtMost is an upper bound")

			monitored := MonitoredObjectsOf(sizes...)
			assert.LessOrEqual(t, MonitoredAtLeast(n, b), monitored, "MonitoredAtLeast is a lower bound")
			assert.GreaterOrEqual(t, MonitoredAtMost(n, b), monitored, "MonitoredAtMost is an upper bound")

			lo, loMon := BilledObjectsAtLeast(config.StorageClassStandardIA, n, b)
			hi, hiMon := BilledObjectsAtMost(config.StorageClassStandardIA, n, b)
			exactGB := sizeGB + float64(exact)/(1<<30)
			assert.LessOrEqual(t, lo.ClassGB, exactGB+1e-12)
			assert.GreaterOrEqual(t, hi.ClassGB, exactGB-1e-12)
			assert.LessOrEqual(t, loMon, monitored)
			assert.GreaterOrEqual(t, hiMon, monitored)
		})
	}
}

func TestShortfallAndMonitoredBounds2469(t *testing.T) {
	for _, tt := range []struct {
		objects, bytes         int64
		shortfall, least, most int64
	}{
		{0, 0, 0, 0, 0},
		{-1, -1, 0, 0, 0},
		{1, 0, SmallObjectBytes, 0, 0},
		{1, 1 << 20, 0, 1, 1},
		{10, 1 << 20, 9 * SmallObjectBytes, 0, 8},
		{1000, 1000 * (SmallObjectBytes - 1), 1000*SmallObjectBytes - SmallObjectBytes, 0, 999},
		{1000, 1000*(SmallObjectBytes-1) + 1, 1000*SmallObjectBytes - SmallObjectBytes, 1, 999},
		{2, 2 * S3MaxObjectBytes, SmallObjectBytes, 2, 2},
	} {
		t.Run(fmt.Sprintf("%d objects of %d bytes", tt.objects, tt.bytes), func(t *testing.T) {
			assert.Equal(t, tt.shortfall, ShortfallAtMost(tt.objects, tt.bytes), "ShortfallAtMost")
			assert.Equal(t, tt.least, MonitoredAtLeast(tt.objects, tt.bytes), "MonitoredAtLeast")
			assert.Equal(t, tt.most, MonitoredAtMost(tt.objects, tt.bytes), "MonitoredAtMost")
		})
	}
	assert.Positive(t, ShortfallAtMost(1<<62, 0), "a count past what int64 multiplies saturates")
}

// moves2469 is whether a lifecycle rule moves an object of size to class
// under a bucket's TransitionDefaultMinimumObjectSize, or, filtered, under a
// rule whose size filter moves objects of any size.
func moves2469(setting string, class config.StorageClass, size int64) bool {
	switch {
	case size >= SmallObjectBytes || setting == "a size filter":
		return true
	case setting == "varies_by_storage_class":
		return class == config.StorageClassGlacier || class == config.StorageClassDeepArchive
	default: // all_storage_classes_128K
		return false
	}
}

// exactTransition2469 is what S3 bills a month for objects of sizes moved by
// a lifecycle rule to class under setting, at class's price rate and
// STANDARD's standard: each object left in STANDARD at its size, each moved
// one at the class's minimum and with its overhead.
func exactTransition2469(setting string, class config.StorageClass, sizes []int64, rate, standard float64) float64 {
	var cost float64
	for _, s := range sizes {
		if !moves2469(setting, class, s) {
			cost += float64(s) / (1 << 30) * standard
			continue
		}
		switch class {
		case config.StorageClassGlacier, config.StorageClassDeepArchive:
			cost += (float64(s)+ArchiveOverheadClassBytes)/(1<<30)*rate + ArchiveOverheadStandardBytes/(1<<30)*standard
		default:
			cost += float64(max(s, MinBillableObjectBytes(class))) / (1 << 30) * rate
		}
	}
	return cost
}

// TestTransitionedAtMost_BoundsEveryDistribution2469: for each class a
// lifecycle rule moves objects to, under both TransitionDefaultMinimumObjectSize
// settings and a size filter, at the table's prices and at others, the
// larger of TransitionedAtMost's bills is at least what S3 bills each
// distribution: all tiny, all just under 128 KB, mixed, all large and more.
func TestTransitionedAtMost_BoundsEveryDistribution2469(t *testing.T) {
	classes := []config.StorageClass{config.StorageClassStandardIA, config.StorageClassOneZoneIA,
		config.StorageClassGlacierIR, config.StorageClassGlacier, config.StorageClassDeepArchive,
		config.StorageClassIntelligentTiering}
	settings := []string{"all_storage_classes_128K", "varies_by_storage_class", "a size filter"}
	for _, class := range classes {
		for _, prices := range [][2]float64{
			{StoragePrice(class), StoragePrice(config.StorageClassStandard)},
			{0.001, 0.1},    // STANDARD far dearer
			{0.0229, 0.023}, // about the same
		} {
			for _, setting := range settings {
				for name, sizes := range distributions2469() {
					n, b := total2469(sizes)
					bills := TransitionedAtMost(class, n, b)
					bound := 0.0
					for _, bill := range bills {
						bound = max(bound, bill.ClassGB*prices[0]+bill.StandardGB*prices[1])
					}
					exact := exactTransition2469(setting, class, sizes, prices[0], prices[1])
					assert.GreaterOrEqual(t, bound, exact*(1-1e-12),
						"%s at $%v (STANDARD $%v), %s, %s: the bound is under the exact bill", class, prices[0], prices[1], setting, name)
				}
			}
		}
	}
}
