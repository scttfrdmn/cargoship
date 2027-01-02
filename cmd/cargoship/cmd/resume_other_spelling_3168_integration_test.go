//go:build integration

package cmd

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCreateUploadResume_LooksUnderTheOtherSpellingsFirst pins the #3251
// review, finding 1, and the delta review's first finding. A direct upload
// before v0.52.0 to s3://b/x//y kept its manifest under x//y/uploads/<id>/
// and stored its files under the prefix as path.Join cleans it,
// x/y/uploads/<id>/files/; one from v0.31.0 to v0.43.0 to s3://b/p/ kept its
// manifest in the pre-floor tree p//uploads/<id>/ and its files under
// p/uploads/<id>/files/. `create upload --resume --upload-id <id>` to the
// canonical prefix, on a host with no state of it, found no manifest of it
// there, started the upload afresh under its ID, stored this source's files
// over its files, and then swept away those its own manifest doesn't name.
// #3168 removed the check that refused it (#2381) with nothing in its place,
// and the look that replaced it skipped the pre-floor trees. The resume of
// an ID no record of this release proves now makes the look delete,
// scuttle and purge make (manifest.CheckOldLayouts), and refuses, storing and
// deleting nothing, while an object is there, or while S3 denies the look,
// naming the grant.
func TestCreateUploadResume_LooksUnderTheOtherSpellingsFirst(t *testing.T) {
	for _, tc := range []struct {
		name          string
		typed, prefix string // where the older release stored the manifest, and the canonical prefix
		denied        bool   // S3 denies the listing of the manifest's root
		want          []string
	}{
		{name: "a manifest under x//y", typed: "x3168r//y", prefix: "x3168r/y", want: []string{
			"/x3168r//y/uploads/", "another spelling of", "where a release before v0.58.0 stored uploads"}},
		{name: "a look S3 denies", typed: "x3168r//y", prefix: "x3168r/y", denied: true, want: []string{
			"x3168r//y/uploads/", "s3:ListBucket"}},
		{name: "a manifest in the pre-floor tree p//uploads/", typed: "p3251r/", prefix: "p3251r", want: []string{
			"/p3251r//uploads/", "where a release before v0.58.0 stored the uploads of"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			id := "20261201-3168000000000001"
			top, _, _ := strings.Cut(tc.prefix, "/") // what e.keys lists under
			// The upload an older release stored: its manifest under the
			// prefix as it joined it, its files under the prefix cleaned.
			root := tc.typed + "/" + manifest.UploadKey("", id, "")
			e.putObject(t, root+manifest.ManifestFileNameGZ, "cargoship-test 3168 manifest")
			theirs := []string{manifest.UploadKey(tc.prefix, id, "files/a.txt"), manifest.UploadKey(tc.prefix, id, "files/b.txt")}
			for _, k := range theirs {
				e.putObject(t, k, "cargoship-test 3168 theirs")
			}
			if tc.denied {
				denyListing3010(t, root)
			} else {
				sweepEndpoint(t, "2026-01-01T00:00:00.000Z", false, false) // its files stored long ago, as the sweep takes them
			}
			before := e.keys(t, top)
			assert.Contains(t, before, root+manifest.ManifestFileNameGZ)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3168 ours a\n",
				"c.txt": "cargoship-test 3168 ours c\n"})

			out, err := e.createUpload(t, src, "--prefix", tc.prefix, "--resume", "--upload-id", id)
			if assert.Error(t, err, "the resume must not run over an older release's upload:\n%s", out) {
				for _, w := range tc.want {
					assert.ErrorContains(t, err, w)
				}
			}
			after := e.keys(t, top)
			assert.Equal(t, before, after, "nothing is stored or deleted:\n%s", out)
			for _, k := range theirs {
				assert.True(t, slices.Contains(after, k), "%s stays", k)
				assert.Equal(t, "cargoship-test 3168 theirs", string(e.object(t, k)), "%s isn't overwritten", k)
			}
		})
	}
}
