//go:build integration

package cmd

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDelete_ARootedUploadsCleanedRootsObjectsAreEachNamedOnce pins the
// #2782 review, round 6, 2. A direct upload held rooted, stored by a
// release before v0.44.0 to s3://b//x//y, has two roots under the prefix
// path.Join cleaned: its rooted one, /x/y/uploads/<id>/, whose objects the
// manifest doesn't name delete keeps and names (printKeptUnderCleanedRoot),
// and the one a direct upload to s3://b/x//y stored in, x/y/uploads/<id>/,
// whose objects it doesn't take Not deleted names (cleanedLeft). The two
// differ by the leading slash, so each object is named once, under the line
// of its own root, for either layout and either spelling of the URL.
func TestDelete_ARootedUploadsCleanedRootsObjectsAreEachNamedOnce(t *testing.T) {
	for _, resumed := range []bool{false, true} {
		for _, at := range []string{"x//y", "/x//y"} {
			t.Run(fmt.Sprintf("resumed %v, at %s", resumed, at), func(t *testing.T) {
				e := newVersionedUploadEmulator(t)
				id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
				e.rootedCleaned2143(t, id, resumed)
				rooted := "/x/y/uploads/" + id + "/"
				plain := "x/y/uploads/" + id + "/"
				e.putObject(t, rooted+"files/extra.txt", "cargoship-test 2782 r6 rooted\n")
				e.putObject(t, plain+"files/plain.txt", "cargoship-test 2782 r6 plain\n")

				out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+at+"/uploads/"+id, "--region", testRegion, "--dry-run")
				require.NoError(t, err, out)
				t.Log(out)
				for root, key := range map[string]string{rooted: rooted + "files/extra.txt", plain: plain + "files/plain.txt"} {
					assert.Equal(t, 1, strings.Count(out, "     - s3://"+e.bucket+"/"+key+"\n"), "%s is named once", key)
					assert.Contains(t, out, "   Not deleted:      1 object(s) under s3://"+e.bucket+"/"+root)
				}
			})
		}
	}
}
