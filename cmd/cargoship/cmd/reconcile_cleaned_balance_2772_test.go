package cmd

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// record2772 records upload V's entry at location, size bytes in objects
// objects of STANDARD, in project p.
func record2772(t *testing.T, location string, size, objects int64) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
		StorageClass: cargoconfig.StorageClassStandard, SizeBytes: size, StoredBytes: size, Objects: objects, Location: location}},
		"us-east-1", "V", "p", nil))
}

// TestBudgetReconcile_ABalanceInAnUploadCleanedBooksItsFilesOnce pins
// #2772. V, a direct upload to x//y before v0.52.0, has its files a.txt and
// b.txt in x/y/uploads/V/files/, which its manifest records, and a balance's
// chunk in its root there, beside them; V has an entry open at both x//y and
// x/y. The listing of x/y, which holds a balance's chunk of V, was left whole
// (#2110), so the files the listing of x//y measures were counted at both,
// and V was held at x//y as well, the chunk beside its files/ counted by no
// listing it measures (#2696): with c.txt beside them too, 42 bytes were
// booked at x/y and 35 at x//y for 42 stored. The files are taken out of the
// listing of x/y now, as when it holds no balance's chunk, while what is left
// of it holds the chunk, so the run books what is stored, once.
func TestBudgetReconcile_ABalanceInAnUploadCleanedBooksItsFilesOnce(t *testing.T) {
	const chunk = "x/y/uploads/V/shard-0/chunk-rebalance-1.tar.zst"
	for _, tc := range []struct {
		name      string
		besideTxt bool     // c.txt, 5 bytes, is beside V's files/ under x/y too
		atXY      [2]int64 // V's entry at x/y: bytes, objects
		atXXY     [2]int64 // V's entry at x//y: bytes, objects
		want      map[string]int64
	}{
		{name: "a balance's chunk beside the files", atXY: [2]int64{7, 1}, atXXY: [2]int64{30, 2},
			want: map[string]int64{"s3://b/x/y STANDARD": 7, "s3://b/x//y STANDARD": 30}},
		// As the issue has it. c.txt, which the entry at x//y booked too, is
		// counted at x/y; how the cut of the entry at x//y by it is booked
		// is #2768's, which this test leaves open.
		{name: "a balance's chunk and c.txt beside the files", besideTxt: true, atXY: [2]int64{5, 1}, atXXY: [2]int64{35, 3},
			want: map[string]int64{"s3://b/x/y STANDARD": 12, "s3://b/x//y STANDARD": 30}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			f.put("b", chunk, 7, s3types.ObjectStorageClassStandard, at)
			if tc.besideTxt {
				f.put("b", "x/y/uploads/V/c.txt", 5, s3types.ObjectStorageClassStandard, at)
			}
			storeManifest2095(t, f, ownV2136, manifestV2136())
			record2772(t, "s3://b/x/y", tc.atXY[0], tc.atXY[1])
			record2772(t, "s3://b/x//y", tc.atXXY[0], tc.atXXY[1])

			var warned bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, project: "p", stderr: &warned})
			require.NoError(t, err, out)
			assert.Equal(t, tc.want, openSizes2480(t), "V's files are booked once: %s%s", out, warned.String())
			assert.NotContains(t, warned.String(), "(#2696)", "V isn't held")
			assert.NotContains(t, out, "\n  gone")
			if tc.besideTxt {
				return // #2768
			}
			for _, d := range []string{"object deleted", "objects deleted", "deleted besides"} {
				assert.NotContains(t, out, d, "nothing of V is booked deleted")
			}
		})
	}
}

// storedBetween is fakeBuckets that stores key, size bytes of STANDARD, when
// the listing of root is first asked for after the listing of after: an
// object stored between two listings of one run. stored is whether it was.
type storedBetween struct {
	*fakeBuckets
	after, root, key string
	size             int64
	stored           bool
}

func (s *storedBetween) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if !s.stored && in.ContinuationToken == nil && aws.ToString(in.Prefix) == s.root && slices.Contains(s.listed, "b/"+s.after) {
		s.put("b", s.key, s.size, s3types.ObjectStorageClassStandard, time.Now().Add(-48*time.Hour))
		s.stored = true
	}
	return s.fakeBuckets.ListObjectsV2(ctx, in, opts...)
}

// TestBudgetReconcile_AFileStoredBetweenTheListingsLeavesABalanceWhole pins
// the #2787 review. V's root under x/y holds a.txt, a balance's chunk and
// c.txt, 40 bytes, beside its files/, when x/y is listed; b.txt is stored
// in its files/ before the listing of x//y counts V's files there, a.txt
// and b.txt. Taking those 30 bytes in 2 objects out of the listing of x/y,
// which never held b.txt, left 27 bytes in 1 object, which holds the chunk's
// 7, so the cut passed, and the run booked V's entry at x/y below the 47
// bytes in 2 objects stored there beside its files. A listing that holds a
// balance's chunks is cut only where it listed each object the other
// listing counted, at the size and in the class it counted: it is left
// whole here, as before #2772, which errs high.
func TestBudgetReconcile_AFileStoredBetweenTheListingsLeavesABalanceWhole(t *testing.T) {
	reconcileStore(t)
	at := time.Now().Add(-48 * time.Hour)
	f := &storedBetween{fakeBuckets: &fakeBuckets{pageSize: 1}, after: "x/y/uploads/", root: "x/y/uploads/V/", key: fileB2136, size: 20}
	f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
	f.put("b", "x/y/uploads/V/shard-0/chunk-rebalance-1.tar.zst", 7, s3types.ObjectStorageClassStandard, at)
	f.put("b", "x/y/uploads/V/c.txt", 40, s3types.ObjectStorageClassStandard, at)
	storeManifest2095(t, f.fakeBuckets, ownV2136, manifestV2136())
	record2772(t, "s3://b/x/y", 47, 2)
	record2772(t, "s3://b/x//y", 30, 2)

	var out, warned bytes.Buffer
	err := runBudgetReconcile(context.Background(), &out, "", reconcileOptions{apply: true, project: "p", stderr: &warned},
		func(context.Context, string) (reconcileClient, func() string, error) {
			return f, func() string { return "us-east-1" }, nil
		})
	require.NoError(t, err, out.String())
	require.True(t, f.stored, "b.txt is stored between the listings of x/y and of x//y, or the test tests nothing: %v", f.listed)
	got := openSizes2480(t)
	assert.GreaterOrEqual(t, got["s3://b/x/y STANDARD"], int64(47),
		"V's entry at x/y isn't booked below the chunk and c.txt stored there: %v\n%s%s", got, out.String(), warned.String())
	for _, d := range []string{"object deleted", "objects deleted", "deleted besides"} {
		assert.NotContains(t, out.String(), d, "nothing of V is booked deleted")
	}
}
