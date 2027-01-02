package pipeline

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseOtherTarget_ANonCanonicalPrefix pins #3167 in the pipeline, in
// the place of the #2132 review's stray-prefix check: a partial manifest
// that records a prefix other than its canonical spelling is refused, before
// the resume writes anything. The pipeline keys objects with the prefix as
// recorded (objectKeyFor), and the readers look only under the canonical
// prefix's uploads/, so such a resume stored its chunks where no reader
// finds them. ResumeTargetMismatch compares normalized prefixes, so it takes
// one recorded "/x" for a resume to x. No release since v0.58.0 records such
// a prefix: each write refuses it.
func TestRefuseOtherTarget_ANonCanonicalPrefix(t *testing.T) {
	for _, tc := range []struct {
		prefix, canonical string
		refused           bool
	}{
		{prefix: ""},
		{prefix: "x"},
		{prefix: "x/y"},
		{prefix: "team/uploads"},
		{"x/", "x", true},
		{"x//y", "x/y", true},
		{"x/./y", "x/y", true},
		{"x/..", "", true},
		{"/x", "x", true},
		{"/", "", true},
		{"//x/y", "x/y", true},
		{"/x/", "x", true},
		{"x//", "x", true},
		{"x/y//", "x/y", true},
		{"//", "", true},
	} {
		t.Run(strconv.Quote(tc.prefix), func(t *testing.T) {
			m := &manifest.Manifest{UploadID: "u", SourcePath: "/src", Bucket: "b", Prefix: tc.prefix}
			err := refuseOtherTarget(m, &PipelineConfig{SourcePath: "/src", S3Bucket: "b", S3Prefix: tc.prefix})
			if !tc.refused {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, "refusing to resume upload u: its partial manifest records the prefix "+strconv.Quote(tc.prefix))
			assert.ErrorContains(t, err, "its canonical spelling is "+strconv.Quote(tc.canonical))
		})
	}
}
