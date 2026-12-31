package manifest

import (
	"errors"
	"testing"
)

// TestETags_AQuotesOnlyETagIsNone pins the #3184 review, round 4, 1: an
// ETag is given only when something is left of it once the whitespace and
// the quotes around it are trimmed. A rewrite on condition of a read whose
// ETag was only quotes sent If-Match: "", which nothing matches, and a
// write whose response gave such an ETag had a Stamp.
func TestETags_AQuotesOnlyETagIsNone(t *testing.T) {
	const key = "p/uploads/u1/manifest.json.gz"
	m := &Manifest{UploadID: "u1", Bucket: "b", Prefix: "p"}
	for _, etag := range []string{"", `""`, ` "" `, "\t"} {
		t.Run("CheckRewrite "+etag, func(t *testing.T) {
			err := ManifestSource{Bucket: "b", Key: key, ETag: etag}.CheckRewrite(m, false)
			if !errors.Is(err, ErrConditionNotApplicable) {
				t.Errorf("CheckRewrite = %v, want ErrConditionNotApplicable: the read gave no ETag", err)
			}
		})
		t.Run("Stamp "+etag, func(t *testing.T) {
			if stamp, ok := (&SentObject{Bucket: "b", Key: key, Body: []byte("x"), ETag: etag}).Stamp(); ok {
				t.Errorf("Stamp = %+v, true; want none: the write's response gave no ETag", stamp)
			}
		})
	}
}

// TestETags_OneObjectQuotedOrBareIsTheSame pins round 4, 1: the ETags of
// one object are the same ETag however a store or a proxy quotes them, or
// pads them with whitespace, and "" matches nothing.
func TestETags_OneObjectQuotedOrBareIsTheSame(t *testing.T) {
	const key = "p/uploads/u1/manifest.json.gz"
	for _, tc := range []struct {
		name string
		a, b string
		same bool
	}{
		{"quoted and bare", `"0123abcd"`, "0123abcd", true},
		{"padded", ` "0123abcd" `, "0123abcd", true},
		{"padded inside the quotes", `" 0123abcd "`, `"0123abcd"`, true},
		{"other", `"0123abcd"`, "4567ef01", false},
		{"quotes only", `""`, `""`, false},
		{"none", "", "", false},
		{"one", "0123abcd", ` "" `, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := ObjectStamp{Key: key, Size: 5, ETag: tc.a}, ObjectStamp{Key: key, Size: 5, ETag: tc.b}
			if got := a.SameObject(b); got != tc.same {
				t.Errorf("SameObject = %v, want %v", got, tc.same)
			}
			if got := SameETag(tc.a, tc.b); got != tc.same {
				t.Errorf("SameETag = %v, want %v", got, tc.same)
			}
			if got := SameETag(tc.b, tc.a); got != tc.same {
				t.Errorf("SameETag, the other way = %v, want %v", got, tc.same)
			}
		})
	}
}
