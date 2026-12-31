package manifest

import "testing"

// TestObjectStamp_SameObjectNeedsAnETag pins the #3184 review, round 2, 1:
// two objects are one only by ETags that are given and equal. Stamps of the
// same key and size with no ETag, as a store or a proxy that drops it
// reports them, were the same object: "" matched "".
func TestObjectStamp_SameObjectNeedsAnETag(t *testing.T) {
	const key = "p/uploads/u1/manifest.json.gz"
	for _, tc := range []struct {
		name string
		a, b string
		same bool
	}{
		{"equal", `"0123abcd"`, "0123abcd", true},
		{"other", `"0123abcd"`, `"4567ef01"`, false},
		{"none", "", "", false},
		{"quotes only", `""`, `""`, false},
		{"one", `"0123abcd"`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := ObjectStamp{Key: key, Size: 5, ETag: tc.a}, ObjectStamp{Key: key, Size: 5, ETag: tc.b}
			if got := a.SameObject(b); got != tc.same {
				t.Errorf("SameObject = %v, want %v", got, tc.same)
			}
		})
	}
}
