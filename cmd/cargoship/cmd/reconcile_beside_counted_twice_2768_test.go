package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// record2768 records upload V's entry at location, size bytes in objects
// objects of STANDARD, in project p.
func record2768(t *testing.T, location string, size, objects int64) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
		StorageClass: cargoconfig.StorageClassStandard, SizeBytes: size, StoredBytes: size, Objects: objects, Location: location}},
		"us-east-1", "V", "p", nil))
}

// TestBudgetReconcile_AnObjectBesideTheCleanedFilesCountedAtBothIsCountedTwice
// pins #2768. V, a direct upload to x//y before v0.52.0, has its files a.txt
// and b.txt in x/y/uploads/V/files/, which its manifest records, and c.txt
// beside them, which it doesn't. Its entry at x//y booked all three, 35
// bytes, and its entry at x/y booked c.txt, which the run's listing of x/y
// counts in it, so the listing of x//y leaves c.txt to it (#2764). The entry
// at x//y was cut to 30, and c.txt booked deleted, with its early deletion,
// while it stays stored and counted at x/y. That share of the cut is a
// count made twice now (#2480), which books no deletion; where the entry at
// x//y books less than its files and c.txt, it doesn't stand for c.txt, and
// a cut is booked deleted, as before.
func TestBudgetReconcile_AnObjectBesideTheCleanedFilesCountedAtBothIsCountedTwice(t *testing.T) {
	for _, tc := range []struct {
		name            string
		booked, objects int64 // V's entry at x//y
		deleted         bool  // the cut is booked as deleted
	}{
		{name: "the entry at x//y books its files and c.txt", booked: 35, objects: 3},
		{name: "the entry at x//y books less than its files and c.txt", booked: 33, objects: 3, deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			f.put("b", "x/y/uploads/V/c.txt", 5, s3types.ObjectStorageClassStandard, at)
			storeManifest2095(t, f, ownV2136, manifestV2136())
			record2768(t, "s3://b/x/y", 5, 1)
			record2768(t, "s3://b/x//y", tc.booked, tc.objects)

			var warned bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, project: "p", stderr: &warned})
			require.NoError(t, err, out)
			assert.Equal(t, map[string]int64{"s3://b/x/y STANDARD": 5, "s3://b/x//y STANDARD": 30}, openSizes2480(t), "%s%s", out,
				warned.String())
			assert.NotContains(t, warned.String(), "(#2696)", "V isn't held")
			if tc.deleted {
				assert.Contains(t, out, "deleted")
				return
			}
			for _, d := range []string{"object deleted", "objects deleted", "deleted besides"} {
				assert.NotContains(t, out, d, "c.txt is counted at x/y")
			}
			assert.Contains(t, out, `counted_twice "V"`)
			assert.Contains(t, out, `its upload's objects beside its files/ under "s3://b/x/y" are counted by its entry there, and `+
				`the entry here stands for them too, so the two counted them twice; none of them was deleted`)
		})
	}
}

// TestListedKeys_CountsAnObjectAsListed pins #2768's match: an object
// beside an upload's files/ under the prefix cleaned is counted there only
// as that listing found it, at its key, size, ETag and time.
func TestListedKeys_CountsAnObjectAsListed(t *testing.T) {
	at := time.Now()
	o := s3types.Object{Key: aws.String("x/y/uploads/V/c.txt"), Size: aws.Int64(5), ETag: aws.String(`"a"`), LastModified: aws.Time(at)}
	k := &listedKeys{ids: map[string]bool{"V": true}, keys: map[string]map[string]bool{}}
	k.note("V", "c.txt", o)
	k.note("W", "c.txt", o)
	k.note("V", "files/a.txt", s3types.Object{Key: aws.String("x/y/uploads/V/files/a.txt"), Size: aws.Int64(1)})
	assert.True(t, k.counts("V", []string{objectIdentityOf(o)}))
	stored := o
	stored.ETag, stored.Size = aws.String(`"b"`), aws.Int64(6)
	assert.False(t, k.counts("V", []string{objectIdentityOf(stored)}), "stored again between the listings")
	assert.False(t, k.counts("W", []string{objectIdentityOf(o)}), "W has no entry at both")
	assert.False(t, k.counts("V", nil))
	assert.False(t, (*listedKeys)(nil).counts("V", []string{objectIdentityOf(o)}))
}
