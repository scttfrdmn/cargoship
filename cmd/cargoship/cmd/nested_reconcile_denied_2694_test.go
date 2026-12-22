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

// TestBudgetReconcile_ANestedUploadWhoseLocationIsntListedStaysTheOuterOnes
// pins the #2718 review's first finding. The listing of an upload's
// location left out every object of an upload nested in its root whose
// open entry records its location, whether or not anything listed that
// location. Where S3 denied listing it, as it may another project's, the
// nested upload's objects were counted nowhere: a run with --apply cut
// the outer upload's entry, which counted them, by their bytes, as
// deleted. An upload is the owner of the objects nested in another's root
// only once the listing of its location has counted them.
func TestBudgetReconcile_ANestedUploadWhoseLocationIsntListedStaysTheOuterOnes(t *testing.T) {
	reconcileStore(t)
	const ia = s3types.ObjectStorageClassStandardIa
	// A's entry counts B's chunk, as a reconcile by a build before #2694
	// measured it.
	recordUploadAt(t, "p", outer2687, "s3://b/nest", cargoconfig.StorageClassStandardIA, 300, 2)
	recordUploadAt(t, "q", inner2687, "s3://b/"+nested2687, cargoconfig.StorageClassStandardIA, 200, 1)
	written := time.Now().Add(-time.Hour)
	f := &fakeBuckets{pageSize: 1000, deniedUnder: []string{"b/" + nested2687 + "/"}}
	f.put("b", "nest/uploads/"+outer2687+"/shard-0/chunk-0.tar.zst", 100, ia, written)
	f.put("b", "nest/uploads/"+outer2687+"/manifest.json.gz", 10, s3types.ObjectStorageClassStandard, written)
	f.put("b", nested2687+"/uploads/"+inner2687+"/shard-0/chunk-0.tar.zst", 200, ia, written)

	var stderr bytes.Buffer
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true, stderr: &stderr})
	require.NoError(t, err, out)
	assert.Contains(t, stderr.String(), `warning: S3 denied listing "s3://b/`+nested2687+`"`)
	for _, e := range accrualEntryOf(t, outer2687) {
		if e.Class == cargoconfig.StorageClassStandardIA {
			assert.Empty(t, e.Closes, "A's entry isn't cut by the chunk of B's that nothing listed:\n%s", out)
		}
	}
}
