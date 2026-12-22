package cmd

import (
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
// prefixes (manifest.UploadsPrefixes, z/../c/uploads/ and
// z/../c//uploads/), and an upload's location under one of those has the
// listed location for a prefix, so it sorts after it, and is listed first.
// Under the prefix cleaned, the listing counts only the files A's manifest
// names, and strays in its files/ in no root that holds a manifest
// (addCleanedFiles), never B's objects.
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
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: file, Size: 100}}})
			f.put("b", at+"/uploads/"+inner2687+"/shard-0/chunk-0.tar.zst", 200, ia, written)
			f.put("b", at+"/uploads/"+inner2687+"/manifest.json.gz", 20, std, written)
			recordUploadAt(t, "p", outer2687, "s3://b/z/../c", cargoconfig.StorageClassStandard, 100, 1)
			recordUploadAt(t, "p", inner2687, "s3://b/"+at, cargoconfig.StorageClassStandardIA, 200, 1)
			require.Less(t, "s3://b/"+at, "s3://b/z/../c", "B's location sorts before A's, so A's is listed first")

			for range 2 {
				out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
				require.NoError(t, err, out)
				for _, id := range []string{outer2687, inner2687} {
					for _, e := range accrualEntryOf(t, id) {
						assert.Empty(t, e.Closes, "upload %s's entry counts its own objects alone: %s", id, out)
					}
				}
				assert.Contains(t, out, "Unchanged: 2 entries agree with the listing", out)
			}
		})
	}
}
