package cmd

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetReconcile_ARunThatCantDecideKeepsTheRecordsDecision pins the
// #2558 review's M1 on #2539. The listing record says where a run counted
// V's files, at s3://b/x/y (files_at), and each run with --apply records
// its own listing's. A run that never reached V's decision recorded none,
// so it erased the decision without deciding against it: V's manifest at
// s3://b/x//y unreadable for one run, or x/y's listing denied to a run of
// another project. G, which --adopt opened at x//y for copies of the
// files, was then taken to stand for the files again once the copies were
// deleted: E was closed as counted twice, and G kept 30 B, which is #2539
// itself. A run that can't decide carries the record's decision on while
// an entry of V is open at x/y, moving no data, so the deletion and its
// early deletion are booked.
func TestBudgetReconcile_ARunThatCantDecideKeepsTheRecordsDecision(t *testing.T) {
	both := []string{"s3://b/x/y", "s3://b/x//y"}
	for _, tc := range []struct {
		name string
		// undecided makes f's next run unable to decide, and gives that
		// run's options and what undoes it.
		undecided func(f *fakeBuckets) (reconcileOptions, func())
	}{
		{"V's manifest at x//y can't be read", func(f *fakeBuckets) (reconcileOptions, func()) {
			good := f.bodies["b"][ownV2136]
			f.bodies["b"][ownV2136] = []byte("not a manifest")
			return reconcileOptions{apply: true, locations: both}, func() { f.bodies["b"][ownV2136] = good }
		}},
		{"S3 denies x/y's listing to a run of another project", func(f *fakeBuckets) (reconcileOptions, func()) {
			f.deniedPrefixes = map[string]bool{"b/x/y/uploads/": true}
			return reconcileOptions{apply: true, project: "q", locations: []string{"s3://b/x//y"}}, func() { f.deniedPrefixes = nil }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ia := s3types.ObjectStorageClassStandardIa
			ledger := reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, ia, at)
			f.put("b", fileB2136, 20, ia, at)
			storeManifest2095(t, f, ownV2136, manifestV2136())
			recordV2480(t, "", cargoconfig.StorageClassStandardIA, 30)
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
			require.NoError(t, err, out)
			copies := []string{"x//y/uploads/V/files/a.txt", "x//y/uploads/V/files/b.txt"}
			f.put("b", copies[0], 10, ia, at)
			f.put("b", copies[1], 20, ia, at)
			out, err = reconcileRun(t, f, reconcileOptions{apply: true, adopt: true, project: "p", locations: both})
			require.NoError(t, err, out)
			sizes := map[string]int64{"s3://b/x/y STANDARD_IA": 30, "s3://b/x//y STANDARD_IA": 30}
			require.Equal(t, sizes, openSizes2480(t), out)
			g := entriesAt2480(t, "s3://b/x//y")
			require.Len(t, g, 1)
			require.Equal(t, "s3://b/x/y", recordFilesAt2539(t, ledger)["s3://b/x//y V"], "the adopt run kept the files at x/y")

			opts, undo := tc.undecided(f)
			out, err = reconcileRun(t, f, opts)
			require.NoError(t, err, out)
			undo()
			assert.Equal(t, sizes, openSizes2480(t), "the run that can't decide changes nothing: %s", out)
			assert.Equal(t, "s3://b/x/y", recordFilesAt2539(t, ledger)["s3://b/x//y V"],
				"the run that couldn't decide keeps the decision, while E is open at x/y")

			now := time.Now().UTC()
			startsAt2496(t, ledger, map[string]time.Time{"s3://b/x/y": now.AddDate(0, 0, -60), "s3://b/x//y": now.AddDate(0, 0, -20)})
			f.objects["b"] = slices.DeleteFunc(f.objects["b"], func(o s3types.Object) bool {
				return slices.Contains(copies, aws.ToString(o.Key))
			})
			out, err = reconcileRun(t, f, reconcileOptions{apply: true, locations: both})
			require.NoError(t, err, out)
			assert.NotContains(t, out, "counted_twice", "G counted the copies, not the files")
			assert.Equal(t, map[string]int64{"s3://b/x/y STANDARD_IA": 30}, openSizes2480(t),
				"E keeps the files, and G's copies are gone: %s", out)
			var closed cost.AccrualEntry
			for _, e := range accrualEntryOf(t, "V") {
				if e.ID == g[0].ID {
					closed = e
				}
			}
			_, isClosed := closed.ClosedAt()
			require.True(t, isClosed, "G is closed: %s", out)
			lines := linesNaming2480(out, []cost.AccrualEntry{closed})
			require.Len(t, lines, 1, out)
			assert.Contains(t, lines[0], "; early deletion", "the copies were deleted 20 days into STANDARD_IA's 30 days")
		})
	}
}

// recordFilesAt2539 is the listing record beside ledger's files_at, by
// location and upload ("s3://b/x//y V"), "" where an upload has none.
func recordFilesAt2539(t *testing.T, ledger string) map[string]string {
	t.Helper()
	var record struct {
		Listings []struct {
			Location string `json:"location"`
			Uploads  []struct {
				Upload  string `json:"upload"`
				FilesAt string `json:"files_at"`
			} `json:"uploads"`
		} `json:"listings"`
	}
	require.NoError(t, json.Unmarshal(fileBytes(t, listingRecordOf(ledger)), &record))
	out := map[string]string{}
	for _, l := range record.Listings {
		for _, u := range l.Uploads {
			out[l.Location+" "+u.Upload] = u.FilesAt
		}
	}
	return out
}
