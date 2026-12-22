package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetReconcile_AnUnmeasuredUploadsCleanedCountsCutNothing pins the
// #2718 review's first finding, round 4. V, a direct upload before #2052
// to s3://b/x//y, stores its files under x/y, where an earlier run placed
// an entry of V that counts them (30 B in 2 objects); V's entry at x//y
// counts 5 B in 1 object. The run leaves V unmeasured at x//y: an upload B
// is stored inside V's root there, and S3 denies the run the listing of
// B's location, project q's; or V's rooted root holds objects
// (holdRootedRoots). The listing of x//y still returned what it counted of
// V's files under x/y (addCleanedFiles), and leaveCleanedCounted took them
// out of x/y's listing on that count: as counted twice, by an entry at x//y
// that "stands for" them only because an unmeasured listing holds nothing
// to compare with it. So V's entry at x/y was closed by its files, with no
// early deletion, while V's 5 B entry at x//y doesn't count them, which
// errs low. An unmeasured upload's counts under the prefix cleaned are
// dropped with its data, so x/y's listing keeps them.
func TestBudgetReconcile_AnUnmeasuredUploadsCleanedCountsCutNothing(t *testing.T) {
	const nestedXY = "x//y/uploads/V/nested"
	for _, tc := range []struct {
		name string
		// at is where V's entry at x//y is recorded; why, the reason V is
		// left unmeasured there.
		at, why string
		nested  bool
	}{
		{name: "a nested location S3 denies", at: "s3://b/x//y", nested: true,
			why: `S3 denied listing "s3://b/` + nestedXY + `", where an upload stored inside its root is recorded`},
		{name: "objects under its rooted root", at: "s3://b//x//y", why: `"s3://b//x/y/uploads/V/"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			written := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1000, deniedUnder: []string{"b/" + nestedXY + "/"}}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, written)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, written)
			if tc.nested {
				f.put("b", nestedXY+"/uploads/"+inner2687+"/shard-0/chunk-0.tar.zst", 200, s3types.ObjectStorageClassStandardIa, written)
			} else {
				f.put("b", "/x/y/uploads/V/files/c.txt", 7, s3types.ObjectStorageClassStandard, written)
			}
			storeManifest2095(t, f, ownV2136, manifestV2136())
			recordV2136(t, "") // recorded before v0.52.0, with no location
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
			require.NoError(t, err, out)
			require.Equal(t, "s3://b/x/y", entryV2136(t).Location, "the run places V's entry at x/y, where its files are: %s", out)

			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 5, StoredBytes: 5, Objects: 1,
				Location: tc.at}}, "us-east-1", "V", "p", nil))
			if tc.nested {
				recordUploadAt(t, "q", inner2687, "s3://b/"+nestedXY, cargoconfig.StorageClassStandardIA, 200, 1)
			}

			var stderr bytes.Buffer
			out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true, verbose: true, stderr: &stderr,
				locations: []string{"s3://b/x/y", "s3://b/x//y"}})
			require.NoError(t, err, out)
			assert.Contains(t, out, tc.why, "V is left unmeasured at x//y")
			for _, e := range accrualEntryOf(t, "V") {
				assert.Empty(t, e.Closes, "nothing of V's at %s is closed, on counts from a listing that measured none of V: %s",
					e.Location, out)
			}
			assert.NotContains(t, out, "counted_twice", out)
		})
	}
}
