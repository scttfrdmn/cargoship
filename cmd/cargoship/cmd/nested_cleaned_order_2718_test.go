package cmd

import (
	"bytes"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBudgetReconcile_AnUploadNestedUnderAPrefixCleanedIsCountedOnce pins
// the #2718 review's second finding, round 4, as this build has it. A, a
// direct upload before #2052 to s3://b/z/../c, stores its manifest under
// z/../c and its file under the prefix path.Join cleans it to, c. Upload B
// is stored inside A's root there, at s3://b/c/uploads/A/<in>. The runs
// list the locations last first, and s3://b/c/uploads/A/<in> sorts before
// s3://b/z/../c, so A's location is listed before B's, and B isn't located
// when it is. That doesn't count B in A: the nested rule
// (nestedElsewhere) reads only keys under the location's own uploads
// prefix (manifest.UploadsPrefix, z/../c/uploads/), and an upload's
// location under it has the listed location for a prefix, so it sorts
// after it, and is listed first.
// B is counted once, on its own entry.
//
// #2806: B's root inside A's under the prefix cleaned holds an object named
// like a manifest, B's own, and no name tells whether the objects there are
// B's or files of A's, so A is held as booked (manifest_only), its entry
// left as recorded, rather than measured. It counted none of what that
// root holds for A, by the name alone, where a planted "{}" there hides A's
// files from the count, which errs low. Held, A errs high, and B still bills
// on its own entry alone, so nothing is counted twice.
func TestBudgetReconcile_AnUploadNestedUnderAPrefixCleanedIsCountedOnce(t *testing.T) {
	for _, in := range []string{"nested", "files/sub"} {
		t.Run(in, func(t *testing.T) {
			reconcileStore(t)
			const std, ia = s3types.ObjectStorageClassStandard, s3types.ObjectStorageClassStandardIa
			at := "c/uploads/" + outer2687 + "/" + in
			written := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1000}
			file := "c/uploads/" + outer2687 + "/files/a.txt"
			f.put("b", file, 100, std, written)
			storeManifest2095(t, f, "z/../c/uploads/"+outer2687+"/manifest.json.gz", &manifest.Manifest{Version: manifest.ManifestVersion,
				UploadID: outer2687, Bucket: "b", Prefix: "z/../c", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: file, Size: 100, ObjectETag: "e", Mode: new(uint32(0o644))}}})
			f.put("b", at+"/uploads/"+inner2687+"/shard-0/chunk-0.tar.zst", 200, ia, written)
			f.put("b", at+"/uploads/"+inner2687+"/manifest.json.gz", 20, std, written)
			recordUploadAt(t, "p", outer2687, "s3://b/z/../c", cargoconfig.StorageClassStandard, 100, 1)
			recordUploadAt(t, "p", inner2687, "s3://b/"+at, cargoconfig.StorageClassStandardIA, 200, 1)
			require.Less(t, "s3://b/"+at, "s3://b/z/../c", "B's location sorts before A's, so A's is listed first")

			for range 2 {
				var warned bytes.Buffer
				out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true, stderr: &warned})
				require.NoError(t, err, out)
				for _, id := range []string{outer2687, inner2687} {
					for _, e := range accrualEntryOf(t, id) {
						assert.Empty(t, e.Closes, "upload %s's entry counts its own objects alone: %s", id, out)
					}
				}
				assert.Contains(t, out, "Unchanged: 1 entries agree with the listing", "B's: %s", out)
				assert.Contains(t, out, `manifest_only "`+outer2687+`"`, "A is held as booked: %s", out)
				root := at + "/uploads/" + inner2687 + "/"
				assert.Contains(t, warned.String(), "warning: "+namedHeld2806(root+manifest.ManifestFileNameGZ, root, 1),
					"the hold names B's root and its manifest")
			}
		})
	}
}
