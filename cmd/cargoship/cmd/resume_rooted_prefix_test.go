package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRefuseRootedPrefix pins #2132 (a): a state whose prefix starts with
// "/", as a release before v0.44.0 saved one for `s3://b//x`, is refused,
// with where its objects are, where this release would put its manifest, and
// the upload command that starts it again under the prefix normalized. A
// state of any other prefix, an inner "//" included, isn't refused here.
func TestRefuseRootedPrefix(t *testing.T) {
	for _, tc := range []struct {
		prefix                   string
		stored, manifestAt, dest string // "" when not refused
	}{
		{"/x", "/x/uploads/u/", "x/uploads/u/", "s3://b/x"},
		{"//x/y", "//x/y/uploads/u/", "x/y/uploads/u/", "s3://b/x/y"},
		{"/", "//uploads/u/", "uploads/u/", "s3://b"},
		{"x", "", "", ""},
		{"", "", "", ""},
		{"x//y", "", "", ""},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			err := refuseRootedPrefix(&resume.UploadState{UploadID: "u", Bucket: "b", Prefix: tc.prefix, SourceDir: "/src"})
			if tc.stored == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "upload u was started by a release before v0.44.0 at s3://b/"+tc.prefix+",")
			assert.Contains(t, err.Error(), "under the key prefix "+tc.stored+" in bucket b")
			assert.Contains(t, err.Error(), "its manifest under "+tc.manifestAt+" instead")
			assert.Contains(t, err.Error(), "`cargoship upload '/src' "+tc.dest+"`", "the source is one shell word")
			assert.Contains(t, err.Error(), "`cargoship resume clean u`")
		})
	}
}
