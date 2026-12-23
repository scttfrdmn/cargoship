package cmd

import (
	"bytes"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
		deleted   int64 // what the run books deleted of V's entry at x//y
	}{
		{name: "a balance's chunk beside the files", atXY: [2]int64{7, 1}, atXXY: [2]int64{30, 2},
			want: map[string]int64{"s3://b/x/y STANDARD": 7, "s3://b/x//y STANDARD": 30}},
		// As the issue has it: c.txt, which the entry at x//y booked too, is
		// counted at x/y, and its cut there is booked deleted, which errs
		// high, as no recorded measure shows the entry counted it (#2768).
		{name: "a balance's chunk and c.txt beside the files", besideTxt: true, atXY: [2]int64{5, 1}, atXXY: [2]int64{35, 3},
			want: map[string]int64{"s3://b/x/y STANDARD": 12, "s3://b/x//y STANDARD": 30}, deleted: 5},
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
			record2768(t, "s3://b/x/y", tc.atXY[0], tc.atXY[1])
			record2768(t, "s3://b/x//y", tc.atXXY[0], tc.atXXY[1])

			var warned bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, project: "p", stderr: &warned})
			require.NoError(t, err, out)
			assert.Equal(t, tc.want, openSizes2480(t), "V's files are booked once: %s%s", out, warned.String())
			assert.NotContains(t, warned.String(), "(#2696)", "V isn't held")
			assert.NotContains(t, out, "\n  gone")
			deleted, twice := cuts2768(t, "s3://b/x//y")
			assert.Equal(t, [2]int64{tc.deleted, 0}, [2]int64{deleted, twice}, "booked deleted, and counted twice: %s", out)
			deleted, twice = cuts2768(t, "s3://b/x/y")
			assert.Equal(t, [2]int64{0, 0}, [2]int64{deleted, twice}, "nothing of V at x/y is cut: %s", out)
		})
	}
}
