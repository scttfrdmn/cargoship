package cmd

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRefuseRootedPrefix pins #2132 (a) and its review's B1: a state whose
// prefix starts with "/" or ends in "//" keys the upload's objects where no
// reader looks for them, so its resume is refused, with where its chunks
// and its partial manifest are, where this release would put its manifest,
// the upload command that starts it again under the prefix normalized, and
// how to remove what it stored. A state of any other prefix, a trailing
// slash, an inner "//" and a ".." included, isn't refused here.
func TestRefuseRootedPrefix(t *testing.T) {
	for _, tc := range []struct {
		prefix                            string
		stored, partial, manifestAt, dest string // "" when not refused
	}{
		{"/x", "/x/uploads/u/", "x/uploads/u/manifest.partial.json.gz", "x/uploads/u/", "s3://b/x"},
		{"//x/y", "//x/y/uploads/u/", "x/y/uploads/u/manifest.partial.json.gz", "x/y/uploads/u/", "s3://b/x/y"},
		{"/", "//uploads/u/", "uploads/u/manifest.partial.json.gz", "uploads/u/", "s3://b"},
		{"/x/", "/x//uploads/u/", "x/uploads/u/manifest.partial.json.gz", "x/uploads/u/", "s3://b/x"},
		{"x//", "x///uploads/u/", "x/uploads/u/manifest.partial.json.gz", "x/uploads/u/", "s3://b/x"},
		{"x/y//", "x/y///uploads/u/", "x/y/uploads/u/manifest.partial.json.gz", "x/y/uploads/u/", "s3://b/x/y"},
		{"//", "///uploads/u/", "uploads/u/manifest.partial.json.gz", "uploads/u/", "s3://b"},
		{"x", "", "", "", ""},
		{"", "", "", "", ""},
		{"x/", "", "", "", ""},
		{"x//y", "", "", "", ""},
		{"x/..", "", "", "", ""},
	} {
		t.Run(strconv.Quote(tc.prefix), func(t *testing.T) {
			err := refuseRootedPrefix(&resume.UploadState{UploadID: "u", Bucket: "b", Prefix: tc.prefix, SourceDir: "/src"})
			if tc.stored == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "refusing to resume upload u: its local resume state records the prefix "+
				strconv.Quote(tc.prefix)+",")
			assert.Contains(t, err.Error(), "under the key prefix "+tc.stored+" in bucket b,")
			assert.Contains(t, err.Error(), "its partial manifest at "+tc.partial+".")
			assert.Contains(t, err.Error(), "store the upload's manifest under "+tc.manifestAt+",")
			assert.Contains(t, err.Error(), "`cargoship upload '/src' "+tc.dest+"`", "the source is one shell word")
			assert.Contains(t, err.Error(), "`cargoship resume clean u`")
			assert.Contains(t, err.Error(), "`aws s3 rm 's3://b/"+tc.stored+"' --recursive`")
			assert.Contains(t, err.Error(), "`aws s3 rm 's3://b/"+tc.partial+"'`")
			assert.Contains(t, err.Error(), "`aws s3api list-multipart-uploads --bucket 'b' --prefix '"+tc.stored+"'`")
		})
	}
}
