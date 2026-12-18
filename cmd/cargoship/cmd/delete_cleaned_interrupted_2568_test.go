package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCleanedUploadRoots pins where a delete of an interrupted upload looks
// for its files under the prefix as path.Join cleaned it (#2568): its own
// upload root there, and, for one held rooted, the rooted one (#2143). A
// prefix path.Join leaves as it is, or cleans to the bucket root, has none,
// nor has an upload ID that isn't one key segment.
func TestCleanedUploadRoots(t *testing.T) {
	rooted := &rootedDelete{roots: []string{"/x//y/uploads/V/", "/x/y/uploads/V/"}, own: "/x//y/uploads/V/"}
	for _, tc := range []struct {
		name, prefix, id string
		rooted           *rootedDelete
		want             []string
	}{
		{name: "an interior //", prefix: "x//y", id: "V", want: []string{"x/y/uploads/V/"}},
		{name: "a . segment", prefix: "x/./y", id: "V", want: []string{"x/y/uploads/V/"}},
		{name: "held rooted", prefix: "x//y", id: "V", rooted: rooted, want: []string{"x/y/uploads/V/", "/x/y/uploads/V/"}},
		{name: "a prefix path.Join leaves", prefix: "x/y", id: "V"},
		{name: "a prefix path.Join cleans to the bucket root", prefix: "x/..", id: "V"},
		{name: "an ID that isn't one segment", prefix: "x//y", id: "V/W"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, cleanedUploadRoots(tc.prefix, tc.id, tc.rooted))
		})
	}
}

// TestPartialDataKeys_TakesItsFilesUnderItsCleanedRoot pins #2568's choice
// of keys: of a partial manifest's data objects, those under the upload's own
// roots, and its files in its own root under the prefix cleaned, which it
// records there. A copy's partial manifest, which records the original's ID,
// names the original's files there, and those aren't taken.
func TestPartialDataKeys_TakesItsFilesUnderItsCleanedRoot(t *testing.T) {
	m, files := claimsUploadV()
	for _, tc := range []struct {
		name, id string
		want     []string
	}{
		{name: "its own", id: "V", want: files},
		{name: "a copy's, which records another upload", id: "W", want: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := partialDataKeys(m, m.Prefix, uploadObjectKeys(m, m.Prefix), uploadRoots(m.Prefix, tc.id),
				cleanedUploadRoots(m.Prefix, tc.id, nil))
			assert.Equal(t, tc.want, got)
		})
	}
	t.Run("none without a cleaned root", func(t *testing.T) {
		assert.Empty(t, partialDataKeys(m, m.Prefix, uploadObjectKeys(m, m.Prefix), uploadRoots(m.Prefix, "V"), nil))
	})
}

// TestCleanedLeftovers pins which objects of an interrupted upload's files/
// root under the prefix cleaned a delete takes with it that the partial
// manifest doesn't name (#2568): those a resume's sweep takes there
// (manifest.IsCleanedLeftover), and none with a ".", ".." or empty segment
// below the root, nor any outside it.
func TestCleanedLeftovers(t *testing.T) {
	const root = "x/y/uploads/V/files/"
	listed := existingSet{
		root + "a.txt":                1,
		root + "late.txt":             1,
		root + "d/later.txt":          1,
		root + "./dot.txt":            1,
		root + "e//empty.txt":         1,
		"x/y/uploads/V/manifest.json": 1,
		"x/y/uploads/W/files/b.txt":   1,
	}
	assert.Equal(t, []string{root + "d/later.txt", root + "late.txt"}, cleanedLeftovers(listed, root, []string{root + "a.txt"}))
	assert.Nil(t, cleanedLeftovers(listed, "", nil), "no root, none")
}

// TestPrintCleanedFiles pins the plan's lines for the files a delete deletes
// under the prefix cleaned (#2568): those the manifest names there, and
// those an interrupted run left there that its partial manifest doesn't.
// Nothing else it deletes is named by them.
func TestPrintCleanedFiles(t *testing.T) {
	m, files := claimsUploadV()
	late := "x/y/uploads/V/files/late.txt"
	at := manifest.NewObjectKeys(m, m.Prefix)
	for _, tc := range []struct {
		name           string
		deleting, left []string
		want           string
	}{
		{name: "its files and one left", deleting: append(append([]string{"x//y/uploads/V/manifest.partial.json.gz"}, files...),
			late), left: []string{late},
			want: "   Collapsed prefix: 2 files of this upload where a direct upload before v0.52.0 stored them, under the prefix " +
				"with its // or . or .. collapsed; to be deleted with it\n" +
				"     - s3://b/x/y/uploads/V/files/a.txt\n" +
				"     - s3://b/x/y/uploads/V/files/b.txt\n" +
				"   Not in manifest:  1 object(s) under s3://b/x/y/uploads/V/files/ the partial manifest doesn't name, where a " +
				"direct upload before v0.52.0 stored this upload's files: files its run stored there after it last saved the " +
				"partial manifest; deleted with it, as a resume deletes them\n" +
				"     - s3://b/x/y/uploads/V/files/late.txt\n"},
		{name: "one file", deleting: files[1:],
			want: "   Collapsed prefix: 1 file of this upload where a direct upload before v0.52.0 stored it, under the prefix " +
				"with its // or . or .. collapsed; to be deleted with it\n" +
				"     - s3://b/x/y/uploads/V/files/b.txt\n"},
		{name: "none there", deleting: []string{"x//y/uploads/V/manifest.partial.json.gz"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			printCleanedFiles(&b, "b", at, tc.deleting, tc.left, "x/y/uploads/V/files/")
			assert.Equal(t, tc.want, b.String())
		})
	}
}
