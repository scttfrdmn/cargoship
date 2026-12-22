package cmd

import (
	"bytes"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestBudgetReconcile_ARootedNestedLocationIsListedBeforeTheOuterOne pins
// the #2718 review, round 5. A is at s3://b/x/y, and B is recorded at the
// rooted spelling s3://b//x/y/uploads/A/q, which a release before v0.44.0
// recorded. Sorted as typed, B's location comes first, so a listing that
// ran last first would list A's before B's, with B not yet located, and
// count B's chunk in A's entry (both listed), or raise A by it (B's
// location denied). The run lists every location in UploadLocation's form
// (ReconcileLocations), where B's is s3://b/x/y/uploads/A/q, under A's, so
// B's is listed first: A's entry counts its own chunk alone, or, with B's
// location denied, A is left unmeasured.
func TestBudgetReconcile_ARootedNestedLocationIsListedBeforeTheOuterOne(t *testing.T) {
	const ia, std = s3types.ObjectStorageClassStandardIa, s3types.ObjectStorageClassStandard
	nestedAt := "x/y/uploads/" + outer2687 + "/q"
	for _, tc := range []struct {
		name   string
		denied bool
		under  string // where B's objects are: nestedAt, or its rooted root
	}{
		{name: "listed", under: nestedAt},
		{name: "denied", denied: true, under: nestedAt},
		{name: "at its rooted root", under: "/" + nestedAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			project := "p"
			f := &fakeBuckets{pageSize: 1000}
			if tc.denied {
				project = "q"
				f.deniedUnder = []string{"b/" + nestedAt + "/"}
			}
			written := time.Now().Add(-48 * time.Hour)
			f.put("b", "x/y/uploads/"+outer2687+"/shard-0/chunk-0.tar.zst", 100, ia, written)
			f.put("b", "x/y/uploads/"+outer2687+"/manifest.json.gz", 10, std, written)
			f.put("b", tc.under+"/uploads/"+inner2687+"/shard-0/chunk-0.tar.zst", 200, ia, written)
			f.put("b", tc.under+"/uploads/"+inner2687+"/manifest.json.gz", 20, std, written)
			recordUploadAt(t, "p", outer2687, "s3://b/x/y", cargoconfig.StorageClassStandardIA, 100, 1)
			recordUploadAt(t, project, inner2687, "s3://b//"+nestedAt, cargoconfig.StorageClassStandardIA, 200, 1)
			es := accrualEntryOf(t, inner2687)
			require.Len(t, es, 1)
			require.Equal(t, "s3://b//"+nestedAt, es[0].Location, "B's entry keeps the rooted spelling")
			require.Less(t, "s3://b//"+nestedAt, "s3://b/x/y", "sorted as typed, B's location comes first")

			var stderr bytes.Buffer
			for range 2 {
				out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true, verbose: true, stderr: &stderr})
				require.NoError(t, err, out)
				for _, id := range []string{outer2687, inner2687} {
					for _, e := range accrualEntryOf(t, id) {
						assert.Empty(t, e.Closes, "upload %s's entry: %s", id, out)
					}
				}
				switch {
				case tc.denied:
					assert.Contains(t, stderr.String(), `warning: S3 denied listing "s3://b/`+nestedAt+`"`)
					assert.Contains(t, out, `S3 denied listing "s3://b/`+nestedAt+`", where an upload stored inside its root is recorded`,
						"A is left unmeasured")
				case tc.under == nestedAt:
					assert.Contains(t, out, `"s3://b/`+nestedAt+`": 1 uploads`, "B's location is listed in UploadLocation's form")
					assert.Contains(t, out, "Unchanged: 2 entries agree with the listing", out)
				default:
					// A's listing reads none of B's objects under its
					// rooted root; B's holds B there, unmeasured.
					assert.Contains(t, out, "Unchanged: 1 entries agree with the listing", out)
					assert.Contains(t, out, `manifest_only "`+inner2687+`"`, out)
					assert.Contains(t, out, `"s3://b//`+nestedAt+`/uploads/`+inner2687+`/", where a release before v0.52.0 stored`, out)
				}
			}
			for _, e := range accrualEntryOf(t, outer2687) {
				assert.Len(t, e.Closes, 0)
			}
		})
	}
}
