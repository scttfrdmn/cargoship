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

// TestBudgetReconcile_ADeletionOfOwnDataAtXXYIsBookedThoughTheFilesMatchIt
// pins #2539. V's files are under s3://b/x/y, where its entry E is placed,
// and the user copies them to the prefix as typed, s3://b/x//y, which a run
// with --adopt adopts there, as V's own data (G), beside E. The copies are
// then deleted outside CargoShip, 20 days into STANDARD_IA's 30. What is
// left at x//y, the files its listing counts through V's manifest (#2095),
// is as large as G, so G was taken to stand for them: E was closed as
// counted twice, which books no early deletion, and G was left as it was.
// The copies' deletion was booked nowhere, nor its early deletion, which S3
// bills. G was opened for V's own data there, not for the files, so it
// never stands for them: E keeps them, and G is closed, as the copies
// were deleted, with its early deletion.
func TestBudgetReconcile_ADeletionOfOwnDataAtXXYIsBookedThoughTheFilesMatchIt(t *testing.T) {
	ia := s3types.ObjectStorageClassStandardIa
	both := []string{"s3://b/x/y", "s3://b/x//y"}
	ledger := reconcileStore(t)
	at := time.Now().Add(-48 * time.Hour)
	f := &fakeBuckets{pageSize: 1}
	f.put("b", fileA2136, 10, ia, at)
	f.put("b", fileB2136, 20, ia, at)
	storeManifest2095(t, f, ownV2136, manifestV2136())
	recordV2480(t, "", cargoconfig.StorageClassStandardIA, 30)
	out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
	require.NoError(t, err, out)
	require.Equal(t, "s3://b/x/y", entryV2136(t).Location, out)
	copies := []string{"x//y/uploads/V/files/a.txt", "x//y/uploads/V/files/b.txt"}
	f.put("b", copies[0], 10, ia, at)
	f.put("b", copies[1], 20, ia, at)
	out, err = reconcileRun(t, f, reconcileOptions{apply: true, adopt: true, project: "p", locations: both})
	require.NoError(t, err, out)
	require.Equal(t, map[string]int64{"s3://b/x/y STANDARD_IA": 30, "s3://b/x//y STANDARD_IA": 30}, openSizes2480(t),
		"the copies are adopted at x//y, beside E, which keeps the files: %s", out)
	g := entriesAt2480(t, "s3://b/x//y")
	require.Len(t, g, 1)
	// The listing record says where the run counted the files: a format 2
	// document, which a release that reads format 1 alone refuses.
	var record struct {
		Format   int `json:"format"`
		Listings []struct {
			Location string `json:"location"`
			Uploads  []struct {
				Upload  string `json:"upload"`
				FilesAt string `json:"files_at"`
			} `json:"uploads"`
		} `json:"listings"`
	}
	require.NoError(t, json.Unmarshal(fileBytes(t, listingRecordOf(ledger)), &record))
	assert.Equal(t, 2, record.Format)
	filesAt := map[string]string{}
	for _, l := range record.Listings {
		for _, u := range l.Uploads {
			filesAt[l.Location+" "+u.Upload] = u.FilesAt
		}
	}
	assert.Equal(t, map[string]string{"s3://b/x//y V": "s3://b/x/y", "s3://b/x/y V": ""}, filesAt)

	now := time.Now().UTC()
	startsAt2496(t, ledger, map[string]time.Time{"s3://b/x/y": now.AddDate(0, 0, -60), "s3://b/x//y": now.AddDate(0, 0, -20)})
	f.objects["b"] = slices.DeleteFunc(f.objects["b"], func(o s3types.Object) bool {
		return slices.Contains(copies, aws.ToString(o.Key))
	})

	out, err = reconcileRun(t, f, reconcileOptions{apply: true, locations: both})
	require.NoError(t, err, out)
	t.Log(out)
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
	for _, c := range closed.Closes {
		assert.False(t, c.Duplicate, "the copies were deleted: G's close ends data, not a count")
	}
	lines := linesNaming2480(out, []cost.AccrualEntry{closed})
	require.Len(t, lines, 1, out)
	assert.Contains(t, lines[0], "; early deletion", "the copies were deleted 20 days into STANDARD_IA's 30 days")

	out, err = reconcileRun(t, f, reconcileOptions{apply: true, locations: both})
	require.NoError(t, err, out)
	assert.Equal(t, map[string]int64{"s3://b/x/y STANDARD_IA": 30}, openSizes2480(t), "a rerun changes nothing: %s", out)
	assert.NotContains(t, out, "counted_twice")
}
