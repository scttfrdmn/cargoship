package pricingfallback

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// each is n objects of size bytes.
func each(n int, size int64) []int64 {
	s := make([]int64, n)
	for i := range s {
		s[i] = size
	}
	return s
}

// s3Billed is what S3 bills objects of sizes at a 128 KB minimum, in bytes,
// and how many of them INTELLIGENT_TIERING monitors.
func s3Billed(sizes []int64) (billed, monitored int64) {
	for _, s := range sizes {
		billed += max(s, SmallObjectBytes)
		if s >= IntelligentTieringMonitoredBytes {
			monitored++
		}
	}
	return billed, monitored
}

// total is the bytes of sizes.
func total(sizes []int64) int64 {
	var b int64
	for _, s := range sizes {
		b += s
	}
	return b
}

// TestSmallObjects_BoundIsExactForTheSetAndHighForPartOfIt pins #2198's
// rules: for a set of objects, its small objects bill it as S3 does, each
// object at the 128 KB minimum and the monitoring fee on each of 128 KB or
// more; for any part of the set, the bound is never below what S3 bills that
// part, whichever objects it is.
func TestSmallObjects_BoundIsExactForTheSetAndHighForPartOfIt(t *testing.T) {
	small, large := each(900, 4*1024), each(100, 5<<20)
	set := append(append([]int64{}, small...), large...)
	s := SmallObjectsOf(set...)
	require.NoError(t, s.Validate(int64(len(set)), total(set)))
	assert.Equal(t, SmallObjects{Objects: 900, Bytes: 900 * 4 * 1024}, s)

	n, b := int64(len(set)), total(set)
	billed, monitored := s3Billed(set)
	shortfall, got := s.Bound(n, b, n, b)
	assert.Equal(t, billed-b, shortfall, "the set's own: exact")
	assert.Equal(t, monitored, got)

	for name, part := range map[string][]int64{
		"the small ones":      small,
		"the large ones":      large,
		"half of each":        append(append([]int64{}, small[:450]...), large[:50]...),
		"one small":           small[:1],
		"one large":           large[:1],
		"none":                nil,
		"all but a small one": set[1:],
	} {
		pb, pm := s3Billed(part)
		shortfall, mon := s.Bound(n, b, int64(len(part)), total(part))
		assert.GreaterOrEqual(t, shortfall, pb-total(part), "%s: the minimum errs high", name)
		assert.GreaterOrEqual(t, mon, pm, "%s: the fee errs high", name)
		assert.LessOrEqual(t, shortfall, s.Shortfall(), "%s: no more than the set's", name)
	}
	// Bounded by what is gone, too: of 900 objects of 3.6 MB gone, no more
	// than 28 can be 128 KB or more, so no more than 28 of the 100 left are
	// small.
	shortfall, _ = s.Bound(n, b, 100, total(large))
	assert.Equal(t, int64(28*SmallObjectBytes), shortfall, "the large ones left")

	// A set that grew counts the objects added as small and monitored.
	shortfall, mon := s.Bound(n, b, n+10, b+10)
	assert.Equal(t, s.Shortfall()+10*SmallObjectBytes, shortfall)
	assert.Equal(t, int64(110), mon)
}

// TestSmallObjects_ValidateRefusesWhatCantBeASetsSmallObjects pins
// SmallObjects.Validate.
func TestSmallObjects_ValidateRefusesWhatCantBeASetsSmallObjects(t *testing.T) {
	for name, c := range map[string]struct {
		s              SmallObjects
		objects, bytes int64
	}{
		"negative objects":          {SmallObjects{Objects: -1}, 1, 1},
		"negative bytes":            {SmallObjects{Bytes: -1}, 1, 1},
		"more objects than the set": {SmallObjects{Objects: 2, Bytes: 2}, 1, 10},
		"more bytes than the set":   {SmallObjects{Objects: 1, Bytes: 10}, 1, 5},
		"one of 128 KB":             {SmallObjects{Objects: 1, Bytes: SmallObjectBytes}, 1, SmallObjectBytes},
		"bytes in no object":        {SmallObjects{Bytes: 1}, 1, 1},
	} {
		assert.Error(t, c.s.Validate(c.objects, c.bytes), name)
	}
	assert.NoError(t, SmallObjects{}.Validate(0, 0), "none")
	assert.NoError(t, SmallObjects{Objects: 2}.Validate(2, 0), "empty objects")
}

// TestBilledObjects_EachObjectWhenKnown: the 128 KB classes bill a mix of
// sizes per object when its small objects are known, and on the average,
// which errs low, when they aren't. INTELLIGENT_TIERING's fee is per
// object of 128 KB or more when known, and on as many as the bytes can
// hold, which errs high, when not. The archive classes' overhead needs no
// sizes.
func TestBilledObjects_EachObjectWhenKnown(t *testing.T) {
	mix := append(each(900, 4*1024), each(100, 1<<20)...)
	s := SmallObjectsOf(mix...)
	n, b := int64(len(mix)), total(mix)
	gb := float64(b) / (1 << 30)
	billed, monitored := s3Billed(mix)
	for _, class := range Classes() {
		got, mon := BilledObjects(class, n, b, &s, n, b)
		avg, avgMon := BilledObjects(class, n, b, nil, n, b)
		want := BilledStorageGB(class, int(n), gb, gb*1024*1024/float64(n))
		if MinBillableObjectBytes(class) == SmallObjectBytes {
			want.ClassGB = float64(billed) / (1 << 30)
			assert.Less(t, avg.ClassGB, want.ClassGB, "%s: the average errs low", class)
		}
		assert.InDelta(t, want.ClassGB, got.ClassGB, 1e-15, "%s: storage", class)
		assert.InDelta(t, want.StandardGB, got.StandardGB, 1e-15, "%s: STANDARD's part", class)
		assert.Equal(t, monitored, mon, "%s: monitored, known", class)
		assert.GreaterOrEqual(t, avgMon, monitored, "%s: monitored, not known, errs high", class)
		assert.Equal(t, MonitoredAtMost(n, b), avgMon)
	}
	assert.Zero(t, MonitoringCostOf(config.StorageClassStandard, 100))
	assert.InDelta(t, 0.25, MonitoringCostOf(config.StorageClassIntelligentTiering, 100_000), 1e-12)
	assert.Equal(t, int64(1), MonitoredAtMost(10, SmallObjectBytes+1), "10 objects of 128 KB and a byte: one can be monitored")
}
