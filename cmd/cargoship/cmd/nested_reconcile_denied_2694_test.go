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

// TestBudgetReconcile_ANestedUploadWhoseLocationIsntListedDoesntCutTheOuterOne
// pins the #2718 review's first finding. The listing of an upload's
// location left out every object of an upload nested in its root whose
// open entry records its location, whether or not anything listed that
// location. Where S3 denied listing it, as it may another project's, the
// nested upload's objects were counted nowhere: a run with --apply cut
// the outer upload's entry, which counted them, by their bytes, as
// deleted. An upload is the owner of the objects nested in another's root
// only once the listing of its location has counted them; until then the
// outer upload is left unmeasured (round 3, the test below).
func TestBudgetReconcile_ANestedUploadWhoseLocationIsntListedDoesntCutTheOuterOne(t *testing.T) {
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

// TestBudgetReconcile_ADeniedNestedLocationLeavesTheOuterUploadUnmeasured
// pins the #2718 review's second finding, round 3. A's entry counts its own
// chunk alone, as a run that listed B's location cut it to. Where S3 denied
// a run of project p the listing of B's location (project q's), A's listing
// counted B's chunk in A's, as a build before #2694 did, so the run raised
// A's entry by it, and the next run that listed B's location cut it again,
// booked deleted with its early deletion: once for each run S3 denied the
// listing. A is left unmeasured on such a run instead: neither raised nor
// cut, and the reason says why.
func TestBudgetReconcile_ADeniedNestedLocationLeavesTheOuterUploadUnmeasured(t *testing.T) {
	reconcileStore(t)
	const ia = s3types.ObjectStorageClassStandardIa
	recordUploadAt(t, "p", outer2687, "s3://b/nest", cargoconfig.StorageClassStandardIA, 100, 1)
	recordUploadAt(t, "q", inner2687, "s3://b/"+nested2687, cargoconfig.StorageClassStandardIA, 200, 1)
	written := time.Now().Add(-time.Hour)
	f := &fakeBuckets{pageSize: 1000, deniedUnder: []string{"b/" + nested2687 + "/"}}
	f.put("b", "nest/uploads/"+outer2687+"/shard-0/chunk-0.tar.zst", 100, ia, written)
	f.put("b", "nest/uploads/"+outer2687+"/manifest.json.gz", 10, s3types.ObjectStorageClassStandard, written)
	f.put("b", nested2687+"/uploads/"+inner2687+"/shard-0/chunk-0.tar.zst", 200, ia, written)
	f.put("b", nested2687+"/uploads/"+inner2687+"/manifest.json.gz", 20, s3types.ObjectStorageClassStandard, written)
	closesOfA := func() int {
		t.Helper()
		n := 0
		for _, e := range accrualEntryOf(t, outer2687) {
			n += len(e.Closes)
		}
		return n
	}

	var stderr bytes.Buffer
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true, verbose: true, stderr: &stderr})
	require.NoError(t, err, out)
	assert.Contains(t, stderr.String(), `warning: S3 denied listing "s3://b/`+nested2687+`"`)
	assert.Zero(t, closesOfA(), "A's entry isn't raised by B's chunk, which its listing can't tell from its own:\n%s", out)
	assert.Contains(t, out, `S3 denied listing "s3://b/`+nested2687+`", where an upload stored inside its root is recorded`)

	f.deniedUnder = nil
	out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
	require.NoError(t, err, out)
	assert.Zero(t, closesOfA(), "nor cut by it again once the listing finds it B's:\n%s", out)
}
