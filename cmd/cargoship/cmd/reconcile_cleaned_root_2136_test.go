package cmd

import (
	"bytes"
	"context"
	"io"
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

// The tests of #2136 use a stub lister: the emulator stores x//y/k and x/y/k
// at one path (#2142).

const (
	fileA2136 = "x/y/uploads/V/files/a.txt"
	fileB2136 = "x/y/uploads/V/files/b.txt"
	ownV2136  = "x//y/uploads/V/manifest.json.gz"
	// heldV2136 is the reason a reconcile holds V, stored at s3://b/x//y,
	// whose manifest is gone while its root under x/y holds objects.
	heldV2136 = `no manifest of it is stored under "s3://b/x//y" to name its files, and its root under the prefix cleaned, ` +
		`"s3://b/x/y/uploads/V/", holds objects, which may be files of it a direct upload before v0.52.0 stored there, or another ` +
		`upload's stored at "s3://b/x/y": reconcile counts none of its data, since a count without them would book them as deleted`
)

// manifestV2136 is V's manifest, a direct upload before #2052 to s3://b/x//y
// whose files are under x/y.
func manifestV2136() *manifest.Manifest {
	return &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
		Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: fileA2136, Size: 10}, {Path: "/src/b.txt", S3Key: fileB2136, Size: 20}}}
}

// recordV2136 records upload V in the budget store, 30 bytes in 2 objects at
// location.
func recordV2136(t *testing.T, location string) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
		StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 30, StoredBytes: 30, Objects: 2,
		Location: location}}, "us-east-1", "V", "p", nil))
}

// entryV2136 is V's one accrual entry.
func entryV2136(t *testing.T) cost.AccrualEntry {
	t.Helper()
	es := accrualEntryOf(t, "V")
	require.Len(t, es, 1)
	return es[0]
}

// keysIn is every key f's bucket b holds.
func keysIn(f *fakeBuckets) []string {
	var keys []string
	for _, o := range f.objects["b"] {
		keys = append(keys, aws.ToString(o.Key))
	}
	return keys
}

// TestBudgetReconcile_AfterAPruneHoldsWhatItLeftUnderTheCleanedPrefix pins
// #2136. A prune of V, a direct version before #2052 at s3://b/x//y, deletes
// its manifest, and leaves files of it under the prefix cleaned, x/y, when S3
// refuses to delete one, or when another version's manifest names them
// (keysNotNamedBy). The prune's record keeps V's entry open on them (#2131).
// Then nothing tied them to V: a reconcile of s3://b/x//y found no manifest
// of V, and closed its entry as gone while S3 bills them, which errs low.
// It lists V's root under the prefix cleaned now, as it does an upload's
// whose manifest it reads (#2137), and holds the entry, unmeasured, while
// that root holds objects. Once they are deleted, it closes it as gone.
func TestBudgetReconcile_AfterAPruneHoldsWhatItLeftUnderTheCleanedPrefix(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name             string
		deletes, deleted []string
		closes           int // V's closes once the prune is recorded
	}{
		{name: "a prune S3 refused a file of", deletes: []string{fileA2136, fileB2136, ownV2136}, deleted: []string{fileA2136, ownV2136},
			closes: 1},
		{name: "a prune that kept every file, as one does that another version names", deletes: []string{ownV2136},
			deleted: []string{ownV2136}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			reconcileStore(t)
			m := manifestV2136()
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			storeManifest2095(t, f, ownV2136, m)
			recordV2136(t, "s3://b/x//y")

			var errW bytes.Buffer
			rec := listBeforeDeletion(ctx, &errW, f, "b", cost.ClosePrune, []uploadAt{{prefix: "x//y", id: "V"}}, tc.deletes,
				cleanedFilesOf("x//y", m))
			require.NotNil(t, rec, errW.String())
			removeObjects(f, "b", tc.deleted)
			rec.record(ctx, io.Discard, &errW, tc.deleted)
			e := entryV2136(t)
			require.Len(t, e.Closes, tc.closes, errW.String())
			require.False(t, e.Closes != nil && e.Closes[0].Whole, "the prune leaves V's entry open on what it left")

			out, err := reconcileRun(t, f, reconcileOptions{apply: true})
			require.NoError(t, err, out)
			t.Log(out)
			assert.NotRegexp(t, `gone\s+"V"`, out, "V's files under x/y are stored")
			assert.Contains(t, out, heldV2136)
			assert.Len(t, entryV2136(t).Closes, tc.closes, "the reconcile closes none of V's entry")

			removeObjects(f, "b", keysIn(f))
			out, err = reconcileRun(t, f, reconcileOptions{apply: true})
			require.NoError(t, err, out)
			assert.Regexp(t, `gone\s+"V"`, out, "with none of V stored, the reconcile closes it")
			e = entryV2136(t)
			_, closed := e.ClosedAt()
			assert.True(t, closed)
		})
	}
}

// TestBudgetReconcile_ListsTheCleanedRootOfAnUploadWithNoManifest pins how
// #2136 judges V's entry at s3://b/x//y when the listing there finds no
// manifest of V. Its root under the prefix cleaned, x/y/uploads/V/, is
// listed, a page of it at most, and:
//   - one that holds objects, V's files or not (a manifest there is the
//     upload's stored at x/y, #2088 review H1), holds V's entry unmeasured,
//     naming the root, with none of V counted, as addCleanedFiles refuses an
//     upload it can't count whole;
//   - one S3 denies listing does too, naming the denial;
//   - an empty one leaves V gone, as before.
//
// An upload whose manifest is listed is counted as before, and a location
// path.Join leaves makes no request more.
func TestBudgetReconcile_ListsTheCleanedRootOfAnUploadWithNoManifest(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name     string
		location string
		stored   map[string]int64
		manifest bool   // V's manifest is stored at x//y
		denied   string // a prefix of b S3 denies listing
		// want is what the reconcile does with V's entry: "held", with the
		// reason held names, "gone" or "counted".
		want string
		held string
	}{
		{name: "the issue's: another version's manifest names V's files", location: "s3://b/x//y",
			stored: map[string]int64{fileA2136: 10, fileB2136: 20}, want: "held", held: heldV2136},
		{name: "a root that holds a manifest, the upload's stored at x/y", location: "s3://b/x//y",
			stored: map[string]int64{fileA2136: 10, "x/y/uploads/V/manifest.json.gz": 9}, want: "held", held: heldV2136},
		{name: "S3 denies listing that root", location: "s3://b/x//y", stored: map[string]int64{fileA2136: 10},
			denied: "x/y/uploads/V/", want: "held",
			held: `no manifest of it is stored under "s3://b/x//y" to name its files, and S3 denied listing its root under the ` +
				`prefix cleaned, "s3://b/x/y/uploads/V/" (list "s3://b/x/y/uploads/V/": api error AccessDenied: Access Denied): ` +
				`reconcile counts none of its data, since a count without them would book them as deleted`},
		{name: "a file of it under x//y too", location: "s3://b/x//y",
			stored: map[string]int64{fileA2136: 10, "x//y/uploads/V/files/c.txt": 5}, want: "held", held: heldV2136},
		{name: "an empty root", location: "s3://b/x//y", want: "gone"},
		{name: "its manifest stored", location: "s3://b/x//y", stored: map[string]int64{fileA2136: 10, fileB2136: 20},
			manifest: true, want: "counted"},
		{name: "a location path.Join leaves", location: "s3://b/x/y", want: "gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			if tc.denied != "" {
				f.deniedPrefixes["b/"+tc.denied] = true
			}
			for k, n := range tc.stored {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, at)
			}
			if tc.manifest {
				storeManifest2095(t, f, ownV2136, manifestV2136())
			}
			// W's manifest names V's files, as an older binary's compaction
			// wrote one (#2088 refuses it since).
			storeManifest2095(t, f, "x//y/uploads/W/manifest.json.gz", &manifest.Manifest{Version: manifest.ManifestVersion,
				UploadID: "W", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: fileA2136, Size: 10}}})
			recordV2136(t, tc.location)

			var stderr bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, stderr: &stderr})
			require.NoError(t, err, out)
			t.Log(out, stderr.String())
			e := entryV2136(t)
			switch tc.want {
			case "held":
				assert.Contains(t, out, tc.held)
				assert.Regexp(t, `manifest_only\s+"V"`, out)
				assert.Empty(t, e.Closes, "none of V's entry is closed")
				n := 0
				for _, l := range f.listed {
					if l == "b/x/y/uploads/V/" {
						n++
					}
				}
				assert.Equal(t, 1, n, "one page of the root is listed: %q", f.listed)
			case "gone":
				assert.Regexp(t, `gone\s+"V"`, out)
				_, closed := e.ClosedAt()
				assert.True(t, closed)
			case "counted":
				assert.NotContains(t, out, `"V"`, "V's entry agrees with what is stored")
				assert.Empty(t, e.Closes)
			}
			if tc.location == "s3://b/x/y" {
				assert.Equal(t, []string{"b/x/y/uploads/", "b/x/y//uploads/"}, f.listed, "the location's own roots alone are listed")
			}
		})
	}
}
