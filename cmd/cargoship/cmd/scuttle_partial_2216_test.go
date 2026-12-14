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

// TestDeletionRecord_ASweepInsideAnUploadsRootCountsWhatIsLeftOfIt pins
// #2216: a sweep (a scuttle) of a prefix inside upload U's root listed only
// that prefix after the deletion, found nothing of U left, and closed U's
// entry whole, though U's other file is stored. The record lists the rest of
// U's roots now, and closes only what was deleted. When S3 refuses that
// listing, what is left of U can't be told, so U is left out of the record,
// warned of, its entry open as it is.
func TestDeletionRecord_ASweepInsideAnUploadsRootCountsWhatIsLeftOfIt(t *testing.T) {
	const (
		kept = "p/uploads/U/files/a.txt"
		gone = "p/uploads/U/files/sub/b.txt"
		man  = "p/uploads/U/manifest.json.gz"
	)
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name   string
		denied string // the root S3 refuses listing after the deletion
	}{
		{name: "the rest of its root listed"},
		{name: "its root refused", denied: "b/p/uploads/U/"},
		{name: "its pre-#1012 root refused", denied: "b/p//uploads/U/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			f.put("b", kept, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", gone, 20, s3types.ObjectStorageClassStandard, at)
			f.put("b", man, 5, s3types.ObjectStorageClassStandard, at)
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "U", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 30, StoredBytes: 30, Objects: 2,
				Location: "s3://b/p"}}, "us-east-1", "U", "p", nil))

			var out, errW bytes.Buffer
			rec := listBeforeSweep(context.Background(), &errW, f, "b", "p/uploads/U/files/sub/", cost.CloseScuttle, nil, sweptCleaned{})
			require.NotNil(t, rec, errW.String())
			removeObjects(f, "b", []string{gone})
			if tc.denied != "" {
				f.deniedPrefixes[tc.denied] = true
			}
			rec.record(context.Background(), &out, &errW, []string{gone})

			entries := accrualEntryOf(t, "U")
			require.Len(t, entries, 1)
			if tc.denied != "" {
				assert.Empty(t, entries[0].Closes, "what is left of U can't be told, so nothing is closed:\n%s", out.String())
				assert.Contains(t, errW.String(), `The budget store doesn't record this deletion of upload "U": listing what is left of it`)
				assert.NotContains(t, out.String(), "Budget store: closed")
				return
			}
			assert.Empty(t, errW.String())
			require.Len(t, entries[0].Closes, 1, out.String())
			c := entries[0].Closes[0]
			assert.False(t, c.Whole, "a.txt is still stored")
			assert.EqualValues(t, 20, c.StoredBytes)
			assert.EqualValues(t, 1, c.Objects)
			assert.EqualValues(t, 10, c.RemainingBytes)
			assert.EqualValues(t, 1, c.RemainingObjects)
			_, closed := entries[0].ClosedAt()
			assert.False(t, closed)
		})
	}
}
