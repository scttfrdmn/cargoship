package s3

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestReadPricePerGB pins the price a job's download compares reads by
// (#2465 review, round 3's N4): S3 bills each GB read of an object in
// GLACIER_IR, more than of one in STANDARD_IA or ONEZONE_IA, which cost the
// same, and nothing for a read of any other class, an archive class's
// restored copy, or a class it doesn't know.
func TestReadPricePerGB(t *testing.T) {
	for _, class := range []string{"STANDARD", "INTELLIGENT_TIERING", "GLACIER", "DEEP_ARCHIVE",
		"EXPRESS_ONEZONE", "REDUCED_REDUNDANCY", "OUTPOSTS", "glacier_ir", ""} {
		assert.Zero(t, ReadPricePerGB(class), "%q", class)
	}
	ir, ia, oz := ReadPricePerGB("GLACIER_IR"), ReadPricePerGB("STANDARD_IA"), ReadPricePerGB("ONEZONE_IA")
	assert.Positive(t, ia)
	assert.Greater(t, ir, ia, "GLACIER_IR's reads cost more than STANDARD_IA's")
	assert.InDelta(t, ia, oz, 1e-12, "the IA classes' cost the same")
}

// TestReadPricedAt pins when a read the restore priced in one class is
// priced for the class the object is in now (#2465 review, round 2's N3 and
// round 3's N4): when the restore priced it at the price now, or more. So a
// read priced in GLACIER_IR is priced for STANDARD_IA, and not the other way
// round, and one priced in a class whose reads S3 doesn't bill is priced
// only for such a class.
func TestReadPricedAt(t *testing.T) {
	tests := []struct {
		priced, now string
		want        bool
	}{
		{"GLACIER_IR", "GLACIER_IR", true},
		{"GLACIER_IR", "STANDARD_IA", true},
		{"GLACIER_IR", "ONEZONE_IA", true},
		{"STANDARD_IA", "ONEZONE_IA", true},
		{"ONEZONE_IA", "STANDARD_IA", true},
		{"STANDARD_IA", "GLACIER_IR", false},
		{"ONEZONE_IA", "GLACIER_IR", false},
		{"STANDARD", "GLACIER_IR", false},
		{"STANDARD", "STANDARD_IA", false},
		{"INTELLIGENT_TIERING", "ONEZONE_IA", false},
		{"GLACIER", "GLACIER_IR", false},
		{"DEEP_ARCHIVE", "STANDARD_IA", false},
		{"STANDARD", "STANDARD", true},
		{"GLACIER_IR", "STANDARD", true},
		{"STANDARD_IA", "INTELLIGENT_TIERING", true},
		{"STANDARD", "GLACIER", true},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, ReadPricedAt(tt.priced, tt.now), "priced in %s, in %s now", tt.priced, tt.now)
	}
}
