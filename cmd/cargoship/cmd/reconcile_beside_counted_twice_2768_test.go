package cmd

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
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

// cuts2768 is, of V's entries at location, what their closes booked as
// deleted and what as a count made twice (AccrualClose.Duplicate), in bytes,
// of the cuts the tests make.
func cuts2768(t *testing.T, location string) (deleted, twice int64) {
	t.Helper()
	for _, e := range accrualEntryOf(t, "V") {
		if e.Location != location {
			continue
		}
		for _, c := range e.Closes {
			if c.Duplicate {
				twice += c.StoredBytes
			} else {
				deleted += c.StoredBytes
			}
		}
	}
	return deleted, twice
}

// TestBudgetReconcile_AnObjectBesideTheCleanedFilesCountedAtBothIsCountedTwice
// pins #2768. V, a direct upload to x//y before v0.52.0, has its files a.txt
// and b.txt in x/y/uploads/V/files/, and c.txt beside them, which its
// manifest records or doesn't; V has an entry at x/y too, of c.txt, which
// the run's listing of x/y counts in it, so the listing of x//y leaves
// c.txt to it (#2764). The entry at x//y was cut by c.txt, and the cut
// booked deleted, with its early deletion, while c.txt stays stored and
// counted at x/y. That share of the cut is a count made twice now (#2480),
// which books no deletion, where a recorded measure of the entry at x//y
// counted c.txt, as a run with --apply did while V's manifest recorded it,
// and still holds. The #2787 review: it was taken to count c.txt when it
// counted as much as what is stored at x//y and c.txt, which one that never
// booked c.txt does once a.txt is deleted, and of the 10 bytes deleted, 5
// were closed as a count made twice, with no early deletion. Without a
// measure that shows the entry counted c.txt, the cut is booked deleted.
func TestBudgetReconcile_AnObjectBesideTheCleanedFilesCountedAtBothIsCountedTwice(t *testing.T) {
	const besideC = "x/y/uploads/V/c.txt"
	withC := func() *manifest.Manifest {
		m := manifestV2136()
		m.Files = append(m.Files, manifest.FileEntry{Path: "/src/c.txt", S3Key: besideC, Size: 5})
		return m
	}
	for _, tc := range []struct {
		name            string
		booked, objects int64 // V's entry at x//y
		measured        bool  // a run with --apply measures it first, while the manifest records c.txt
		deleteA         bool  // a.txt is deleted before the run
		want            int64 // V's entry at x//y after the run
		deleted, twice  int64 // what the run books of its cut, deleted and counted twice
	}{
		{name: "a recorded measure of the entry at x//y counted c.txt", booked: 35, objects: 3, measured: true, want: 30, twice: 5},
		{name: "a recorded measure counted c.txt, and a.txt is deleted", booked: 35, objects: 3, measured: true, deleteA: true,
			want: 20, deleted: 10, twice: 5},
		// The #2787 review's example.
		{name: "the entry at x//y never booked c.txt, and a.txt is deleted", booked: 30, objects: 2, deleteA: true, want: 20,
			deleted: 10},
		{name: "the entry at x//y books its files and c.txt, but no measure shows it counted c.txt", booked: 35, objects: 3,
			want: 30, deleted: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			f.put("b", besideC, 5, s3types.ObjectStorageClassStandard, at)
			record2768(t, "s3://b/x//y", tc.booked, tc.objects)
			if tc.measured {
				// Before V has an entry at x/y, so the run lists x//y alone.
				storeManifest2095(t, f, ownV2136, withC())
				out, err := reconcileRun(t, f, reconcileOptions{apply: true, project: "p"})
				require.NoError(t, err, out)
				require.Equal(t, map[string]int64{"s3://b/x//y STANDARD": 35}, openSizes2480(t), out)
			}
			record2768(t, "s3://b/x/y", 5, 1)
			// A manifest stored again over V's records none of c.txt.
			storeManifest2095(t, f, ownV2136, manifestV2136())
			if tc.deleteA {
				f.objects["b"] = slices.DeleteFunc(f.objects["b"], func(o s3types.Object) bool { return aws.ToString(o.Key) == fileA2136 })
			}

			var warned bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, project: "p", stderr: &warned})
			require.NoError(t, err, out)
			assert.Equal(t, map[string]int64{"s3://b/x/y STANDARD": 5, "s3://b/x//y STANDARD": tc.want}, openSizes2480(t), "%s%s", out,
				warned.String())
			assert.NotContains(t, warned.String(), "(#2696)", "V isn't held")
			deleted, twice := cuts2768(t, "s3://b/x//y")
			assert.Equal(t, [2]int64{tc.deleted, tc.twice}, [2]int64{deleted, twice}, "booked deleted, and counted twice: %s", out)
			if tc.twice == 0 {
				assert.NotContains(t, out, `counted_twice "V"`)
				return
			}
			assert.Contains(t, out, `its upload's objects beside its files/ under "s3://b/x/y" are counted by its entry there, and a `+
				`listing of "s3://b/x//y" by a run with --apply counted them in this entry, which has been neither cut nor raised since, `+
				`so the two counted them twice`)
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
