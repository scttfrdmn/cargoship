package cmd

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"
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

// scuttle2165 is scuttle2135 with c, f or a client in front of it, for each
// listing and read but the deletion, which removes from f.
func scuttle2165(t *testing.T, f *fakeBuckets, c reconcileClient, sweep string) (out, errOut string) {
	t.Helper()
	ctx := context.Background()
	before, err := listObjectsUnder(ctx, c, "b", []string{sweep})
	require.NoError(t, err)
	deleted := slices.Sorted(maps.Keys(before))
	kept := cleanedRootsKept(ctx, c, "b", sweep, maps.Keys(before))
	var o, e bytes.Buffer
	rec := listBeforeSweep(ctx, &e, c, "b", sweep, cost.CloseScuttle, before, bindKeptCleaned(kept))
	removeObjects(f, "b", deleted)
	rec.record(ctx, &o, &e, deleted)
	return o.String(), e.String()
}

// TestScuttleRecord_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned
// pins #2165. A resume with #2052 of a direct upload before it under x//y
// stores the files again under x//y/uploads/V/files/, and its manifest
// records them there. It keeps, and books, the stopped run's copies of them
// under the prefix cleaned, x/y/uploads/V/files/ (#2125, #2126), and what its
// sweep of that root keeps by its rule (manifest.CleanedLeftoverOf): an
// object in an upload root below the upload's own that holds no manifest
// (keptNested). A scuttle of x//y deletes everything under x//y/ and nothing
// under x/y. Its record bound under the prefix cleaned only the files the
// manifest records there (bindKeptCleaned), none, so it skipped V, found
// nothing of it left, and closed its entry whole while they stay billed,
// which errs low. It counted them then as a delete's record does (#2163), by
// the sweep's rule: the copies, and what the rule keeps.
//
// #2799: every object V's root there holds counts now, whatever the sweep's
// rule says of it, and no root is checked for a manifest. The rule took a
// copy in an upload root below V's that holds an object named like a
// manifest for that upload's, by the name alone, and counted files/ alone,
// so a planted manifest there let the scuttle close V's entry whole while
// V's files stay billed. What another upload's manifest names there is
// counted on V's entry too, which errs high, never low, and a check that
// fails no longer leaves V out of the record.
func TestScuttleRecord_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned(t *testing.T) {
	const (
		own    = "x//y/uploads/V/manifest.json.gz"
		root   = "x/y/uploads/V/files/"
		ca     = root + "a.txt"                   // the copy of a.txt
		cc     = root + "wp/uploads/2024/c.txt"   // the copy of wp/uploads/2024/c.txt, nested
		nested = root + "wp/uploads/2024/old.jpg" // a file the source no longer has, nested
		stray  = root + "gone.txt"
		check  = root + "wp/uploads/2024/manifest."
	)
	files := map[string]int64{"x//y/uploads/V/files/a.txt": 10, "x//y/uploads/V/files/b.txt": 20,
		"x//y/uploads/V/files/wp/uploads/2024/c.txt": 5}
	at := time.Now().Add(-time.Hour)
	left := func(bytes, objects int64) *cost.AccrualClose {
		return &cost.AccrualClose{StoredBytes: 35, Objects: 3, RemainingBytes: bytes, RemainingObjects: objects}
	}
	// short is a close that counts left what V's entry doesn't book, another
	// upload's objects: the deletion is recorded short by them, what is open
	// less what is left (AccrualEntry.deletedOf), which errs high.
	short := &cost.AccrualClose{StoredBytes: 29, Objects: 1}
	shortLeft := func(bytes, objects int64) *cost.AccrualClose {
		c := *short
		c.RemainingBytes, c.RemainingObjects = bytes, objects
		return &c
	}
	for _, tc := range []struct {
		name string
		// stored is what x/y holds, by key. The resume booked each but
		// those of unbooked, and manifests.
		stored   map[string]int64
		unbooked []string
		denied   string // a prefix S3 denies listing
		slow     string // one it fails a listing of with SlowDown
		want     *cost.AccrualClose
	}{
		{name: "a copy and a nested object", stored: map[string]int64{ca: 10, nested: 7}, want: left(17, 2)},
		{name: "a copy", stored: map[string]int64{ca: 10}, want: left(10, 1)},
		{name: "a nested copy", stored: map[string]int64{cc: 5}, want: left(5, 1)},
		{name: "a nested object", stored: map[string]int64{nested: 7}, want: left(7, 1)},
		{name: "an object that is neither a file the manifest records nor a copy of one", stored: map[string]int64{stray: 9},
			want: left(9, 1)},
		{name: "a nested copy in a root that holds a manifest", stored: map[string]int64{cc: 5, root + "wp/uploads/2024/manifest.json.gz": 1},
			unbooked: []string{cc}, want: shortLeft(6, 2)},
		{name: "a copy, and another upload's objects", stored: map[string]int64{ca: 10, root + "d/uploads/B/x.txt": 5,
			root + "d/uploads/B/manifest.json.gz": 1}, unbooked: []string{root + "d/uploads/B/x.txt"}, want: shortLeft(16, 3)},
		{name: "another upload's objects alone", stored: map[string]int64{root + "d/uploads/B/x.txt": 5,
			root + "d/uploads/B/manifest.json.gz": 1}, unbooked: []string{root + "d/uploads/B/x.txt"}, want: shortLeft(6, 2)},
		{name: "a check of its root S3 denies", stored: map[string]int64{ca: 10, nested: 7}, denied: check, want: left(17, 2)},
		{name: "a check that fails otherwise", stored: map[string]int64{ca: 10, nested: 7}, slow: check, want: left(17, 2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src"}
			f := &fakeBuckets{pageSize: 1}
			booked, objects := int64(0), int64(0)
			for _, k := range slices.Sorted(maps.Keys(files)) {
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + strings.TrimPrefix(k, "x//y/uploads/V/files/"), S3Key: k,
					Size: files[k]})
				f.put("b", k, files[k], s3types.ObjectStorageClassStandard, at)
				booked, objects = booked+files[k], objects+1
			}
			for k, n := range tc.stored {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, at)
				if !strings.HasSuffix(k, manifest.ManifestFileNameGZ) && !slices.Contains(tc.unbooked, k) {
					booked, objects = booked+n, objects+1
				}
			}
			storeManifest2095(t, f, own, m)
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			// As the resume books them: the files, and what it kept.
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: booked, StoredBytes: booked, Objects: objects,
				Location: "s3://b/x//y"}}, "us-east-1", "V", "p", nil))
			if tc.denied != "" {
				f.deniedPrefixes = map[string]bool{"b/" + tc.denied: true}
			}
			var c reconcileClient = f
			if tc.slow != "" {
				c = slowDownAt2160{fakeBuckets: f, prefix: tc.slow}
			}

			out, errOut := scuttle2165(t, f, c, "x//y/")
			t.Log(out, errOut)
			for k := range tc.stored {
				require.True(t, slices.ContainsFunc(f.objects["b"], func(o s3types.Object) bool { return aws.ToString(o.Key) == k }),
					"%s is kept: it is outside the prefix", k)
			}

			vs := accrualEntryOf(t, "V")
			require.Len(t, vs, 1)
			require.Len(t, vs[0].Closes, 1, "%+v", vs[0].Closes)
			got := vs[0].Closes[0]
			assert.False(t, got.Whole, "whole")
			assert.Equal(t, []int64{tc.want.StoredBytes, tc.want.Objects, tc.want.RemainingBytes, tc.want.RemainingObjects},
				[]int64{got.StoredBytes, got.Objects, got.RemainingBytes, got.RemainingObjects}, "deleted, and left")
			assert.NotContains(t, errOut, "doesn't record")
		})
	}
}

// TestScuttleRecord_KeepsAnUnresumedUploadsEntryOpenOnWhatIsLeftInItsFilesRoot
// pins #2165 review N1: the scuttle's record binds the files/ root under the
// prefix cleaned of every direct upload whose root there holds objects
// (bindKeptCleaned), so it counts what is left there by the sweep's rule for
// one no resume touched too. V is a direct upload before #2052 to x//y: its
// manifest records its files at x/y/uploads/V/files/, and both are gone
// already, while that root holds an object in an upload root below V's that
// holds no manifest, or one that is neither a file the manifest records nor
// a copy of one. The scuttle of x//y deletes V's manifest alone. Its record
// found nothing of V left, and closed the entry whole. It counts that object
// left now, as a delete's record and `budget reconcile` count it
// (holdCleanedRoots holds the entry while the root holds anything), and the
// scuttle deleted none of V's data, so it records nothing: the entry stays
// open as it is, which errs high until the root is empty. #2799: whatever
// the root holds, so no check of the object's root is made, and one S3
// denies no longer leaves V out of the record.
func TestScuttleRecord_KeepsAnUnresumedUploadsEntryOpenOnWhatIsLeftInItsFilesRoot(t *testing.T) {
	const (
		own    = "x//y/uploads/V/manifest.json.gz"
		root   = "x/y/uploads/V/files/"
		nested = root + "wp/uploads/2024/old.jpg"
		stray  = root + "gone.txt"
		check  = root + "wp/uploads/2024/manifest."
	)
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name   string
		stored map[string]int64 // what x/y holds, by key
		denied string           // a prefix S3 denies listing
		whole  bool             // V's entry is closed whole, else left open with no close
	}{
		{name: "nothing left there", whole: true},
		{name: "an object in an upload root below the upload's own that holds no manifest", stored: map[string]int64{nested: 7}},
		{name: "an object that is neither a file the manifest records nor a copy of one", stored: map[string]int64{stray: 9}},
		{name: "a check of its root S3 denies", stored: map[string]int64{nested: 7}, denied: check},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: root + "a.txt", Size: 10},
					{Path: "/src/b.txt", S3Key: root + "b.txt", Size: 20}}}
			f := &fakeBuckets{pageSize: 1}
			for k, n := range tc.stored {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, at)
			}
			storeManifest2095(t, f, own, m)
			record2135(t, "V", 30, 2)
			if tc.denied != "" {
				f.deniedPrefixes = map[string]bool{"b/" + tc.denied: true}
			}

			out, errOut := scuttle2165(t, f, f, "x//y/")
			t.Log(out, errOut)

			vs := accrualEntryOf(t, "V")
			require.Len(t, vs, 1)
			if tc.whole {
				require.Len(t, vs[0].Closes, 1, "%+v", vs[0].Closes)
				assert.True(t, vs[0].Closes[0].Whole, "none of V is stored: its entry is closed whole")
				return
			}
			assert.Empty(t, vs[0].Closes, "V's entry stays open as it is: what is left in its root there is counted as V's")
			assert.Len(t, openEntries2135(t, "V"), 1, "and accrues")
			assert.NotContains(t, errOut, "doesn't record")
		})
	}
}
