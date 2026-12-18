package cmd

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
//
// Since #2139 the readers find what a release stored under /x/uploads/<id>/
// for a prefix manifest.IsRootedPrefix accepts, so for one it says that
// delete and the listers don't (the #2139 review's Q3), not that no reader
// looks there.
func TestRefuseRootedPrefix(t *testing.T) {
	for _, tc := range []struct {
		prefix                                    string
		stored, direct, partial, manifestAt, dest string // "" when not refused; direct "" when it is stored
	}{
		{"/x", "/x/uploads/u/", "", "x/uploads/u/", "x/uploads/u/", "s3://b/x"},
		{"/x/y", "/x/y/uploads/u/", "", "x/y/uploads/u/", "x/y/uploads/u/", "s3://b/x/y"},
		{"/x//y", "/x//y/uploads/u/", "/x/y/uploads/u/", "x//y/uploads/u/", "x//y/uploads/u/", "s3://b/x//y"},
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
			if manifest.IsRootedPrefix(tc.prefix) {
				assert.Contains(t, msg, "records the prefix "+strconv.Quote(tc.prefix)+", which starts with \"/\" (#2132). "+
					"A release before v0.44.0 saved such a prefix for an upload to s3://BUCKET//PREFIX, and `create "+
					"upload` before v0.45.0 saved its --prefix as typed. The readers find what such a release stored "+
					"under "+tc.stored+", and `cargoship delete` deletes an upload stored there with its manifest, but "+
					"refuses one with no manifest whose objects are there; the commands that list uploads don't look "+
					"there (#2141).")
				assert.Contains(t, msg, "A resume would store the upload's manifest under "+tc.manifestAt+", apart from "+
					"the objects the stopped run stored under "+tc.stored+", so the upload would be held rooted (#2141): "+
					"a version built on it stores a full version, and `cargoship dataset prune` refuses its dataset, "+
					"until it is moved to the prefix or deleted.")
				assert.NotContains(t, msg, "couldn't be deleted", "#2553 review, N4: delete deletes it since #2141")
				assert.NotContains(t, msg, "no reader looks")
				assert.NotContains(t, msg, "couldn't be restored")
			} else {
				assert.Contains(t, msg, "store the upload's manifest under "+tc.manifestAt+", where no reader looks for "+
					"chunks stored under "+tc.stored+", so a chunked upload couldn't be restored.")
			}
			assert.Contains(t, msg, "`cargoship upload /src "+shellarg.Quote(tc.dest)+"`", "the source is one shell word")
			assert.Contains(t, msg, "`cargoship resume clean u`")
			assert.True(t, strings.HasSuffix(msg, "by exactly those keys: see "+pipeline.StrayPrefixRemovalGuide), msg)
		})
	}
}
