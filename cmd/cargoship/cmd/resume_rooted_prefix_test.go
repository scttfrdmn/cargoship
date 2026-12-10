package cmd

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRefuseRootedPrefix pins #2132 (a) and its review's B1: a state whose
// prefix starts with "/" or ends in "//" keys the upload's objects where no
// reader looks for them, so its resume is refused. The refusal names where
// the stopped run's objects are: under the prefix as saved, and, when
// path.Join collapses a "//" in it, as releases before v0.52.0 keyed a
// direct upload's files (the review's second round, M1), under that root
// too. It names the partial manifest, in either form, where this release
// would put the manifest, the upload command that starts it again under the
// prefix normalized, and the guide that says how to remove what it stored.
// A state of any other prefix, a trailing slash, an inner "//" and a ".."
// included, isn't refused here.
func TestRefuseRootedPrefix(t *testing.T) {
	for _, tc := range []struct {
		prefix                                    string
		stored, direct, partial, manifestAt, dest string // "" when not refused; direct "" when it is stored
	}{
		{"/x", "/x/uploads/u/", "", "x/uploads/u/", "x/uploads/u/", "s3://b/x"},
		{"//x/y", "//x/y/uploads/u/", "/x/y/uploads/u/", "x/y/uploads/u/", "x/y/uploads/u/", "s3://b/x/y"},
		{"/", "//uploads/u/", "/uploads/u/", "uploads/u/", "uploads/u/", "s3://b"},
		{"/x/", "/x//uploads/u/", "/x/uploads/u/", "x/uploads/u/", "x/uploads/u/", "s3://b/x"},
		{"x//", "x///uploads/u/", "x/uploads/u/", "x/uploads/u/", "x/uploads/u/", "s3://b/x"},
		{"x/y//", "x/y///uploads/u/", "x/y/uploads/u/", "x/y/uploads/u/", "x/y/uploads/u/", "s3://b/x/y"},
		{"//", "///uploads/u/", "/uploads/u/", "uploads/u/", "uploads/u/", "s3://b"},
		{"x", "", "", "", "", ""},
		{"", "", "", "", "", ""},
		{"x/", "", "", "", "", ""},
		{"x//y", "", "", "", "", ""},
		{"x/..", "", "", "", "", ""},
	} {
		t.Run(strconv.Quote(tc.prefix), func(t *testing.T) {
			err := refuseRootedPrefix(&resume.UploadState{UploadID: "u", Bucket: "b", Prefix: tc.prefix, SourceDir: "/src"})
			if tc.stored == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			msg := err.Error()
			assert.Contains(t, msg, "refusing to resume upload u: its local resume state records the prefix "+
				strconv.Quote(tc.prefix)+",")
			where := "The stopped run's objects are in bucket b, under the key prefix " + tc.stored
			if tc.direct != "" {
				where += ", or, for a direct upload, under " + tc.direct
			} else {
				assert.NotContains(t, msg, "for a direct upload", "a direct upload's files are under the same root")
			}
			assert.Contains(t, msg, where+", and, if a release since v0.44.0 saved its progress, its partial manifest is at "+
				tc.partial+"manifest.partial.json.gz, or "+tc.partial+"manifest.partial.encrypted.json.gz with --encrypt-manifest.")
			assert.Contains(t, msg, "store the upload's manifest under "+tc.manifestAt+", where no reader looks for chunks "+
				"stored under "+tc.stored+", so a chunked upload couldn't be restored.")
			assert.Contains(t, msg, "`cargoship upload '/src' "+tc.dest+"`", "the source is one shell word")
			assert.Contains(t, msg, "`cargoship resume clean u`")
			assert.True(t, strings.HasSuffix(msg, "by exactly those keys: see "+pipeline.StrayPrefixRemovalGuide), msg)
		})
	}
}
