package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// deeper2718 is upload C, stored inside B's root, which is stored inside
// A's (nested2687), and deeperAt2718 its location.
const (
	deeper2718   = "20261221-cccccccccccccccc"
	deeperAt2718 = nested2687 + "/uploads/" + inner2687 + "/deeper"
)

// TestBudgetReconcile_ADeniedUploadNestedTwoDeepLeavesTheOuterUploadUnmeasured
// pins the #2718 review's fourth finding, round 4. Upload C is stored inside
// B's root, and B inside A's. A's entry counts C's chunk, as a reconcile
// before #2694 measured it. S3 denies a run of project p the listing of C's
// location, project q's. The listing of A's location gave C's chunk to the
// deepest upload it is under whose location the run listed, B, and cut A's
// entry by it as B's, while the listing of B's location left B unmeasured,
// since its root holds C's: a cut on a run that measured neither, its
// reason naming the wrong upload. A run now looks for a denied location
// among all the uploads below A's whose roots hold an object, before it
// looks for the deepest listed one, so A is left unmeasured too. Once a run
// lists C's location, A's entry is cut by C's chunk, booked as deleted,
// once, which errs high, and the reason names C.
func TestBudgetReconcile_ADeniedUploadNestedTwoDeepLeavesTheOuterUploadUnmeasured(t *testing.T) {
	reconcileStore(t)
	const ia, std = s3types.ObjectStorageClassStandardIa, s3types.ObjectStorageClassStandard
	recordUploadAt(t, "p", outer2687, "s3://b/nest", cargoconfig.StorageClassStandardIA, 300, 2)
	recordUploadAt(t, "p", inner2687, "s3://b/"+nested2687, cargoconfig.StorageClassStandardIA, 50, 1)
	recordUploadAt(t, "q", deeper2718, "s3://b/"+deeperAt2718, cargoconfig.StorageClassStandardIA, 200, 1)
	written := time.Now().Add(-time.Hour)
	f := &fakeBuckets{pageSize: 1000, deniedUnder: []string{"b/" + deeperAt2718 + "/"}}
	f.put("b", "nest/uploads/"+outer2687+"/shard-0/chunk-0.tar.zst", 100, ia, written)
	f.put("b", "nest/uploads/"+outer2687+"/manifest.json.gz", 10, std, written)
	f.put("b", nested2687+"/uploads/"+inner2687+"/shard-0/chunk-0.tar.zst", 50, ia, written)
	f.put("b", nested2687+"/uploads/"+inner2687+"/manifest.json.gz", 10, std, written)
	f.put("b", deeperAt2718+"/uploads/"+deeper2718+"/shard-0/chunk-0.tar.zst", 200, ia, written)
	f.put("b", deeperAt2718+"/uploads/"+deeper2718+"/manifest.json.gz", 20, std, written)
	closesOf := func(upload string) int {
		t.Helper()
		n := 0
		for _, e := range accrualEntryOf(t, upload) {
			n += len(e.Closes)
		}
		return n
	}

	var stderr bytes.Buffer
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true, verbose: true, stderr: &stderr})
	require.NoError(t, err, out)
	assert.Contains(t, stderr.String(), `warning: S3 denied listing "s3://b/`+deeperAt2718+`"`)
	assert.Zero(t, closesOf(outer2687), "A's entry isn't cut on a run that can't tell whose C's chunk is:\n%s", out)
	assert.Zero(t, closesOf(inner2687), out)
	assert.Equal(t, 2, strings.Count(out, `S3 denied listing "s3://b/`+deeperAt2718+`", where an upload stored inside its root is recorded`),
		"A and B are each left unmeasured, the reason naming C's location:\n%s", out)

	f.deniedUnder = nil
	out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
	require.NoError(t, err, out)
	assert.Equal(t, 1, closesOf(outer2687), "once C's location is listed, A's entry is cut by C's chunk:\n%s", out)
	assert.Contains(t, out, `uploads "`+inner2687+`", "`+deeper2718+`" store 2 objects (250 B) in its class inside its upload's root`,
		"the reason names C, beside B: %s", out)
	assert.Zero(t, closesOf(inner2687), out)
	out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
	require.NoError(t, err, out)
	assert.Equal(t, 1, closesOf(outer2687), "once:\n%s", out)
}
