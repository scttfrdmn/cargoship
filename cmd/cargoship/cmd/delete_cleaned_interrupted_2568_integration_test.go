//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDelete_DeletesTheFilesOfAnInterruptedUploadUnderThePrefixCleaned pins
// #2568. A direct upload to s3://b/x//y that a release before v0.52.0 made
// stored and recorded each file under the prefix as path.Join cleaned it, at
// x/y/uploads/<id>/files/<path>, beside its manifest at x//y/uploads/<id>/
// (#2052). A delete of such an upload that was interrupted took from its
// partial manifest only the keys under its own roots there (#1534), so it
// left the files stored and billed, said "Not looked at" of them (#2567),
// and printed "Deletion complete!". It deletes them as it deletes a final
// manifest's there, under #2088 review H1's binding: not when an upload's
// manifest is stored in a root they are in. So it deletes the copies of its
// files a resume kept there (#2126), as it does a final manifest's, and the
// files its run stored there after it last saved its partial manifest, which
// it never names, by the rule a resume's sweep deletes them by (#2111). The
// plan names each. For one held rooted, the files under /x/y/uploads/<id>/
// (#2143) go too, and one missing there is counted gone (#2567 review, round
// 3).
func TestDelete_DeletesTheFilesOfAnInterruptedUploadUnderThePrefixCleaned(t *testing.T) {
	for _, tc := range []struct {
		name string
		// layout lays upload id, which this build stored under x//y, out as
		// the case has it, and returns the keys of its files there.
		layout func(t *testing.T, e *uploadEmulator, id string) []string
		// gone deletes the first file; leftover stores a file the partial
		// manifest doesn't name in their files/ root, nested in an upload
		// root below the upload's own there; held stores a manifest in the
		// root they are in.
		gone, leftover, nested, held bool
		// copies is whether the files are the copies a resume kept.
		copies bool
	}{
		{name: "its files", layout: beforeTheFix2568},
		{name: "one already gone", layout: beforeTheFix2568, gone: true},
		{name: "a file its partial manifest doesn't name", layout: beforeTheFix2568, leftover: true},
		{name: "one in an upload root below its own", layout: beforeTheFix2568, leftover: true, nested: true},
		{name: "a manifest in their root", layout: beforeTheFix2568, leftover: true, held: true},
		{name: "the copies a resume kept", layout: resumedCopies2568, copies: true},
		{name: "held rooted, one already gone", gone: true,
			layout: func(t *testing.T, e *uploadEmulator, id string) []string { return e.rootedCleaned2143(t, id, true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
			files := tc.layout(t, e, id)
			require.Len(t, files, 2)
			root := files[0][:strings.Index(files[0], "/uploads/"+id+"/")+len("/uploads/"+id+"/")]
			e.interruptUpload(t, "x//y", id)
			url := "s3://" + e.bucket + "/x//y/uploads/" + id
			staleListing(t, nil)
			deleted := files
			if tc.gone {
				e.deleteKeys(t, files[0])
				deleted = files[1:]
			}
			var late, left []string
			if tc.held {
				// manifest.json: the emulator holds manifest.json.gz's body
				// for the partial manifest's root too (#2142).
				left = append(left, root+manifest.ManifestFileName)
				e.putObject(t, left[0], "cargoship-test 2568 another upload's manifest")
			}
			if tc.leftover {
				late = []string{root + "files/late.txt"}
				if tc.nested {
					late = []string{root + "files/wp/uploads/2024/late.txt"} // #2125 review B1′: may be another upload's
				}
				e.putObject(t, late[0], "cargoship-test 2568 stored after the last save")
			}

			for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
				require.NoError(t, err, "%v:\n%s", args, out)
				assert.NotContains(t, out, "Not looked at", "%v: its files are under a root the delete lists", args)
				assert.NotContains(t, out, "Not deleted", "%v", args)
				if tc.gone {
					assert.Contains(t, out, "\n   Already gone:     1 data object(s) the manifest names are not in S3\n", "%v", args)
				} else {
					assert.NotContains(t, out, "Already gone", "%v", args)
				}
				named := append(append([]string(nil), deleted...), late...)
				switch {
				case tc.held:
					assert.Contains(t, out, "\n   Kept:             3 object(s) at the keys an earlier release read or "+
						"stored these objects at; not deleted, they may be another upload's", "%v", args)
					for _, k := range named {
						assert.Contains(t, out, "\n     - "+k+"\n", "%v: the plan names %s", args, k)
					}
					named = nil
				case tc.nested:
					assert.Contains(t, out, "\n   Kept:             1 object(s) at the keys an earlier release read or "+
						"stored these objects at; not deleted, they may be another upload's", "%v", args)
					assert.Contains(t, out, "\n     - "+late[0]+"\n", "%v", args)
					named = deleted
				}
				switch {
				case tc.held:
				case tc.copies:
					assert.Contains(t, out, "\n   Copies:           2 copies of the files where a direct upload before "+
						"v0.52.0 stored them", "%v", args)
				default:
					files := map[int]string{1: "1 file", 2: "2 files"}[len(deleted)] +
						" of this upload where a direct upload before v0.52.0 stored " + map[int]string{1: "it", 2: "them"}[len(deleted)]
					assert.Contains(t, out, "\n   Collapsed prefix: "+files+", under the prefix with its // or . or .. "+
						"collapsed; to be deleted with it\n", "%v", args)
				}
				if tc.leftover && !tc.held && !tc.nested {
					assert.Contains(t, out, "\n   Not in manifest:  1 object(s) under s3://"+e.bucket+"/"+root+"files/ the "+
						"partial manifest doesn't name, where a direct upload before v0.52.0 stored this upload's files: "+
						"files its run stored there after it last saved the partial manifest; deleted with it, as a resume "+
						"deletes them\n", "%v", args)
				}
				for _, k := range named {
					assert.Contains(t, out, "\n     - s3://"+e.bucket+"/"+k+"\n", "%v: the plan names %s", args, k)
				}
				if args[0] == "--yes" {
					assert.Contains(t, out, "\n✅ Deletion complete!\n")
				}
			}

			switch {
			case tc.held:
				left = append(append(left, deleted...), late...)
			case tc.nested:
				left = late
			}
			assert.ElementsMatch(t, left, e.state2143(t), "what is left of the upload")
		})
	}
}

// TestDelete_DeletesNothingOfAnInterruptedUploadWhoseCleanedRootCantBeListed
// pins #2568 where S3 denies listing the upload's files/ root under the
// prefix cleaned, as it does a role whose s3:ListBucket has an s3:prefix
// condition on x//y. The delete can't tell which of the files the partial
// manifest names there are stored, nor which others its run left there, so
// it deletes nothing and names the root, as it does for a final manifest's
// files there. It deleted what was under x//y/uploads/<id>/, and the partial
// manifest last, and left them named by nothing.
func TestDelete_DeletesNothingOfAnInterruptedUploadWhoseCleanedRootCantBeListed(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
	beforeTheFix2568(t, e, id)
	e.interruptUpload(t, "x//y", id)
	staleListing(t, nil)
	root := "x/y/uploads/" + id + "/files/"
	refuseListings2521(t, func(prefix string) bool { return strings.HasPrefix(prefix, "x/y/") })
	before := e.state2143(t)

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/x//y/uploads/" + id, "--region", testRegion},
			args...)...)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Contains(t, err.Error(), "unable to list the objects of upload "+id+", so nothing was deleted: list s3://"+
			e.bucket+"/"+root+": ", "%v", args)
		assert.Contains(t, err.Error(), "AccessDenied", "%v", args)
	}
	assert.ElementsMatch(t, before, e.state2143(t), "nothing is deleted")
}

// beforeTheFix2568 lays upload id under x//y out as a direct upload before
// v0.52.0 stored it (asBeforeTheFix2052), and returns its files' keys there.
func beforeTheFix2568(t *testing.T, e *uploadEmulator, id string) []string {
	t.Helper()
	e.asBeforeTheFix2052(t, "x//y", id)
	files := e.keys(t, "x/y")
	for _, k := range files {
		require.True(t, strings.HasPrefix(k, "x/y/uploads/"+id+"/files/"), k)
	}
	return files
}

// resumedCopies2568 stores, at x/y/uploads/<id>/files/, a copy of each file
// of upload id under x//y with its body, as a resume with #2052 of a direct
// run before it that stopped before its first partial-manifest save kept
// them (#2125), and returns their keys.
func resumedCopies2568(t *testing.T, e *uploadEmulator, id string) []string {
	t.Helper()
	var copies []string
	for _, k := range e.keys(t, "x//y/uploads/"+id+"/files") {
		c := "x/y/" + strings.TrimPrefix(k, "x//y/")
		e.put2141(t, c, e.objectBody(t, k))
		copies = append(copies, c)
	}
	return copies
}
