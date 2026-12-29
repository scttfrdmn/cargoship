package manifest

import (
	"testing"
	"time"
)

// TestMayPredateV051UploadID pins the #2988 review, round 4: only an ID that
// NewUploadID's shape since v0.51.0 has, a UTC date and 16 lowercase hex
// digits, is one a release since v0.51.0 made. One a release before made has
// 8 (pkg/pipeline before #1436), and one given by hand may have any shape.
func TestMayPredateV051UploadID(t *testing.T) {
	made, err := NewUploadID(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{made, false},
		{"20261229-0123456789abcdef", false},
		{"20261120-0a1b2c3d", true},          // a release before v0.51.0
		{"20261229-0123456789ABCDEF", true},  // not hex as NewUploadID writes it
		{"20261229-0123456789abcdeg", true},  // not hex
		{"20261229-0123456789abcdef0", true}, // 17 digits
		{"20261329-0123456789abcdef", true},  // no such date
		{"2026122-90123456789abcdef", true},
		{"20261229_0123456789abcdef", true},
		{"my-upload", true},
		{"", true},
	} {
		if got := MayPredateV051UploadID(tc.id); got != tc.want {
			t.Errorf("MayPredateV051UploadID(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}
