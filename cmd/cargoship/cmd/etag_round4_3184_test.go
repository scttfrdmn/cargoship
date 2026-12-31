package cmd

import (
	"errors"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUnrestorableWrite_AQuotesOnlyETagIsNone pins the #3184 review, round
// 4, 1: a write whose response gave an ETag of only quotes, or whitespace,
// gave none. It was taken for one, so UnlessRestorable stayed unset, the
// pre-#1012 copy was deleted, and the restore's If-Match "" couldn't
// succeed.
func TestUnrestorableWrite_AQuotesOnlyETagIsNone(t *testing.T) {
	for _, tc := range []struct {
		etag         string
		unrestorable bool
	}{
		{"", true},
		{`""`, true},
		{` "" `, true},
		{" ", true},
		{`"0123abcd"`, false},
		{"0123abcd", false},
	} {
		t.Run(tc.etag, func(t *testing.T) {
			err := unrestorableWrite(manifest.ManifestSource{Bucket: "b", Key: "p/uploads/u1/manifest.json.gz",
				ETag: tc.etag}, "the updated manifest of u1")
			if got := err != nil; got != tc.unrestorable {
				t.Fatalf("unrestorableWrite = %v; want unrestorable %v", err, tc.unrestorable)
			}
			if tc.unrestorable && !errors.Is(err, manifest.ErrConditionNotApplicable) {
				t.Errorf("err = %v, want ErrConditionNotApplicable", err)
			}
		})
	}
}
