package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetReconcile_ARecordsEntryPlacedBesideOneAdoptedIsCountedTwice pins
// #2532. V, a direct upload before #2052 to s3://b/x//y, has its files under
// s3://b/x/y and its manifest under x//y. F is the entry a run with --adopt
// opened at x//y for all of V listed there, and E is V's own entry, which
// records no location, on its raw size with no object count, as a direct
// upload's before v0.52.0 does: reconcile adopts beside an entry with no
// location, and says the data may then be counted twice. A run that listed
// both placed E at x//y by its upload ID, where F is, and from then on both
// were skipped as shared_class, so the two counted V twice for good, and
// nothing said so. E is closed as counted twice, a duplicate's close, at
// the snapshot, which books no early deletion, and F counts V alone.
func TestBudgetReconcile_ARecordsEntryPlacedBesideOneAdoptedIsCountedTwice(t *testing.T) {
	both := []string{"s3://b/x/y", "s3://b/x//y"}
	for _, class := range []s3types.ObjectStorageClass{s3types.ObjectStorageClassStandard, s3types.ObjectStorageClassStandardIa} {
		t.Run(string(class), func(t *testing.T) {
			ledger := reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, class, at)
			f.put("b", fileB2136, 20, class, at)
			storeManifest2095(t, f, ownV2136, manifestV2136())
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, adopt: true, project: "p", locations: both})
			require.NoError(t, err, out)
			key := "s3://b/x//y " + string(class)
			require.Equal(t, map[string]int64{key: 30}, openSizes2480(t), out)
			require.Equal(t, cost.AccrualReconciled, entriesAt2480(t, "s3://b/x//y")[0].Origin)

			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClass(class), SizeBytes: 30}}, "us-east-1", "V", "p", nil))
			now := time.Now().UTC()
			startsAt2496(t, ledger, map[string]time.Time{"": now.AddDate(0, 0, -60), "s3://b/x//y": now.AddDate(0, 0, -20)})

			ran := time.Now()
			out, err = reconcileRun(t, f, reconcileOptions{apply: true, locations: both})
			require.NoError(t, err, out)
			assert.NotContains(t, out, "shared_class")
			assert.Contains(t, out, "counted_twice")
			assert.Equal(t, map[string]int64{key: 30}, openSizes2480(t), "V is counted once: %s", out)
			var e cost.AccrualEntry
			for _, o := range accrualEntryOf(t, "V") {
				if o.Origin == cost.AccrualFromRecord {
					e = o
				}
			}
			assert.Equal(t, "s3://b/x//y", e.Location)
			end, closed := e.ClosedAt()
			require.True(t, closed, "E is closed: %s", out)
			assert.False(t, end.Before(ran.Add(-time.Minute)), "at the snapshot, never earlier: %s", end)
			require.NotEmpty(t, e.Closes)
			assert.True(t, e.Closes[len(e.Closes)-1].Duplicate, "a duplicate's close: %+v", e.Closes)
			lines := linesNaming2480(out, []cost.AccrualEntry{e})
			require.Len(t, lines, 2, out)
			assert.Contains(t, lines[0], "located")
			assert.Contains(t, lines[1], "counted_twice")
			for _, line := range lines {
				assert.NotContains(t, line, "; early deletion")
				assert.False(t, strings.Contains(line, "deleted") && !strings.Contains(line, "none of it was deleted"), line)
			}

			out, err = reconcileRun(t, f, reconcileOptions{apply: true, locations: both})
			require.NoError(t, err, out)
			assert.NotContains(t, out, "counted_twice", "a rerun changes nothing more")
			assert.NotContains(t, out, "shared_class")
			assert.Equal(t, map[string]int64{key: 30}, openSizes2480(t), out)
		})
	}
}
