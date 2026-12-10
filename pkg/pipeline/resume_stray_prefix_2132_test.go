package pipeline

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseOtherTarget_AStrayPrefix pins the #2132 review's B1 and B2 in
// the pipeline: a partial manifest that records a prefix the pipeline keys
// objects under where no reader looks for them (objectKeyFor keys them with
// the prefix as given, and the readers look under <p>/uploads/ and
// <p>//uploads/ only) is refused, before the resume writes anything.
// ResumeTargetMismatch compares normalized prefixes, so it took one recorded
// "/x" for a resume to x, which skipped the chunks the partial records, under
// /x/uploads/<id>/, and stored the manifest under x/uploads/<id>/, where no
// reader finds them. Every prefix whose objects are where the readers look,
// a trailing slash, an inner "//" and a ".." included, is resumed as before.
func TestRefuseOtherTarget_AStrayPrefix(t *testing.T) {
	for _, tc := range []struct {
		prefix  string
		refused bool
	}{
		{"", false},
		{"x", false},
		{"x/", false},
		{"x//y", false},
		{"x/..", false},
		{"/x", true},
		{"/", true},
		{"//x/y", true},
		{"/x/", true},
		{"x//", true},
		{"x/y//", true},
		{"//", true},
	} {
		t.Run(strconv.Quote(tc.prefix), func(t *testing.T) {
			m := &manifest.Manifest{UploadID: "u", SourcePath: "/src", Bucket: "b", Prefix: tc.prefix}
			err := refuseOtherTarget(m, &PipelineConfig{SourcePath: "/src", S3Bucket: "b", S3Prefix: tc.prefix})
			if !tc.refused {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, "refusing to resume upload u: its partial manifest records the prefix "+strconv.Quote(tc.prefix))
		})
	}
}
