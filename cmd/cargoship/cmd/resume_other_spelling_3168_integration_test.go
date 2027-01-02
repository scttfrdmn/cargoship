//go:build integration

package cmd

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCreateUploadResume_LooksUnderTheOtherSpellingsFirst pins the #3251
// review, finding 1. A direct upload before v0.52.0 to s3://b/x//y kept its
// manifest under x//y/uploads/<id>/ and stored its files under the prefix
// as path.Join cleans it, x/y/uploads/<id>/files/. `create upload --resume
// --upload-id <id>` to s3://b/x/y, on a host with no state of it, found no
// manifest of it under x/y, started the upload afresh under its ID, stored
// this source's files over its files, and then swept away those its own
// manifest doesn't name. #3168 removed the check that refused it (#2381)
// with nothing in its place. The resume now looks under the other
// spellings of its prefix first (manifest.CheckOtherSpellings) and refuses,
// storing and deleting nothing, while an object is there, or while S3
// denies the look, naming the grant.
func TestCreateUploadResume_LooksUnderTheOtherSpellingsFirst(t *testing.T) {
	for _, tc := range []struct {
		name   string
		denied bool // S3 denies the listing of x//y/uploads/<id>/
		want   []string
	}{
		{name: "a manifest under x//y", want: []string{
			"/x3168r//y/uploads/", "another spelling of", "where a release before v0.58.0 stored uploads"}},
		{name: "a look S3 denies", denied: true, want: []string{
			"x3168r//y/uploads/", "s3:ListBucket"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const typed, prefix = "x3168r//y", "x3168r/y"
			id := "20261201-3168000000000001"
			// The upload before v0.52.0: its manifest under the prefix as
			// typed, its files under the prefix cleaned.
			e.putObject(t, manifest.UploadKey(typed, id, manifest.ManifestFileNameGZ), "cargoship-test 3168 manifest")
			theirs := []string{manifest.UploadKey(prefix, id, "files/a.txt"), manifest.UploadKey(prefix, id, "files/b.txt")}
			for _, k := range theirs {
				e.putObject(t, k, "cargoship-test 3168 theirs")
			}
			if tc.denied {
				denyListing3010(t, manifest.UploadKey(typed, id, ""))
			} else {
				sweepEndpoint(t, "2026-01-01T00:00:00.000Z", false, false) // its files stored long ago, as the sweep takes them
			}
			before := e.keys(t, "x3168r")
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3168 ours a\n",
				"c.txt": "cargoship-test 3168 ours c\n"})

			out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
			if assert.Error(t, err, "the resume must not run over another spelling's upload:\n%s", out) {
				for _, w := range tc.want {
					assert.ErrorContains(t, err, w)
				}
			}
			after := e.keys(t, "x3168r")
			assert.Equal(t, before, after, "nothing is stored or deleted:\n%s", out)
			for _, k := range theirs {
				assert.True(t, slices.Contains(after, k), "%s stays", k)
				assert.Equal(t, "cargoship-test 3168 theirs", string(e.object(t, k)), "%s isn't overwritten", k)
			}
		})
	}
}
