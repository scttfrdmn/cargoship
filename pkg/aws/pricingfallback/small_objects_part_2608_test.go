package pricingfallback

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestSmallObjects_PartBillsAPartAsBoundDoes pins #2608: the small objects
// Part gives a part of a set bill the part, as a set of its own, as Bound
// bills it as part of the set: in STANDARD_IA the most the minimum can add,
// and in INTELLIGENT_TIERING the most objects that can be monitored. Any
// part of the part is then billed no lower than S3 bills it, whichever of
// the set's objects it holds. For the whole set they are the set's own.
func TestSmallObjects_PartBillsAPartAsBoundDoes(t *testing.T) {
	small, large := each(900, 4*1024), each(100, 5<<20)
	set := append(append([]int64{}, small...), large...)
	s := SmallObjectsOf(set...)
	n, b := int64(len(set)), total(set)
	ia, it := config.StorageClassStandardIA, config.StorageClassIntelligentTiering
	for _, class := range []config.StorageClass{ia, it, config.StorageClassGlacierIR, config.StorageClassStandard} {
		assert.Equal(t, s, s.Part(class, n, b, n, b), "%s: the whole set's are its own", class)
	}

	parts := map[string][]int64{
		"the small ones":      small,
		"the large ones":      large,
		"half of each":        append(append([]int64{}, small[:450]...), large[:50]...),
		"one small":           small[:1],
		"one large":           large[:1],
		"all but a small one": set[1:],
		"all but a large one": set[:len(set)-1],
		"the set and 10 more": append(append([]int64{}, set...), each(10, 1)...),
	}
	for name, part := range parts {
		objects, bytes := int64(len(part)), total(part)
		for _, class := range []config.StorageClass{ia, it} {
			p := s.Part(class, n, b, objects, bytes)
			require.NoError(t, p.Validate(objects, bytes), "%s, %s: %+v", name, class, p)

			want, wantMon := BilledObjects(class, objects, bytes, &s, n, b)
			got, gotMon := BilledObjects(class, objects, bytes, &p, objects, bytes)
			if class == ia {
				assert.InDelta(t, want.ClassGB, got.ClassGB, 1e-15, "%s: as Bound bills it", name)
			} else {
				assert.Equal(t, wantMon, gotMon, "%s, %s: as Bound bills it", name, class)
			}

			// Any part of it, whichever objects it holds.
			half := len(part) / 2
			for sub, of := range map[string][]int64{"its first half": part[:half], "its second half": part[half:], "all of it": part} {
				billed, monitored := s3Billed(of)
				got, gotMon := BilledObjects(class, int64(len(of)), total(of), &p, objects, bytes)
				if class == ia {
					assert.GreaterOrEqual(t, got.ClassGB, float64(billed)/(1<<30)-1e-15, "%s, %s: the minimum errs high", name, sub)
				} else {
					assert.GreaterOrEqual(t, gotMon, monitored, "%s, %s: the fee errs high", name, sub)
				}
			}
		}
	}
}

// TestSmallObjects_PartOfFewObjectsWithTheBytesOfMany: a part whose bytes
// are fewer than the shortfall Bound leaves it would put in its small
// objects holds them in its own bytes, which bills it higher, never lower.
func TestSmallObjects_PartOfFewObjectsWithTheBytesOfMany(t *testing.T) {
	s := SmallObjectsOf(each(10, SmallObjectBytes-1)...) // 10 bytes short of the minimum
	n, b := int64(11), int64(10*(SmallObjectBytes-1)+(1<<30))
	shortfall, _ := s.Bound(n, b, 5, 5)
	p := s.Part(config.StorageClassStandardIA, n, b, 5, 5)
	require.NoError(t, p.Validate(5, 5))
	assert.GreaterOrEqual(t, p.Shortfall(), shortfall)
	assert.Equal(t, SmallObjects{Objects: 5, Bytes: 5}, p)
}
