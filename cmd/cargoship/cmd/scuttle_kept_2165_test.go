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
	rec := listBeforeSweep(ctx, &e, c, "b", sweep, cost.CloseScuttle, before, bindKeptCleaned(ctx, c, "b", before, kept))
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
// which errs low. It counts them now as a delete's record does (#2163): the
// copies, and what the sweep's rule keeps, which it names. One that is
// neither a file the manifest records nor a copy of one is counted too, as
// for a delete. When the check of a root fails, denied or not, V is left out
// of the record, its entry open as it is, with a warning naming the root.
//
// Also noted in #2165: a copy in an upload root below V's that holds a
// manifest is that upload's, which the resume didn't book, so it isn't
// counted, nor is anything else in such a root.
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
	whole := &cost.AccrualClose{Whole: true}
	for _, tc := range []struct {
		name string
		// stored is what x/y holds, by key. The resume booked each but
		// those of unbooked, and manifests.
		stored   map[string]int64
		unbooked []string
		denied   string // a prefix S3 denies listing
		slow     string // one it fails a listing of with SlowDown
		want     *cost.AccrualClose
		named    []string // what the record says V's entry stays open on, but the copies
		warns    string   // what it says when it leaves V out (want nil)
	}{
		{name: "a copy and a nested object", stored: map[string]int64{ca: 10, nested: 7}, want: left(17, 2), named: []string{nested}},
		{name: "a copy", stored: map[string]int64{ca: 10}, want: left(10, 1)},
		{name: "a nested copy", stored: map[string]int64{cc: 5}, want: left(5, 1)},
		{name: "a nested object", stored: map[string]int64{nested: 7}, want: left(7, 1), named: []string{nested}},
		{name: "an object that is neither a file the manifest records nor a copy of one", stored: map[string]int64{stray: 9},
			want: left(9, 1), named: []string{stray}},
		{name: "a nested copy in a root that holds a manifest", stored: map[string]int64{cc: 5, root + "wp/uploads/2024/manifest.json.gz": 1},
			unbooked: []string{cc}, want: whole},
		// #2165 review, N2: with copies alone left open on, the record names
		// nothing, not what else the root holds either.
		{name: "a copy, and another upload's objects", stored: map[string]int64{ca: 10, root + "d/uploads/B/x.txt": 5,
			root + "d/uploads/B/manifest.json.gz": 1}, unbooked: []string{root + "d/uploads/B/x.txt"}, want: left(10, 1)},
		{name: "another upload's objects alone", stored: map[string]int64{root + "d/uploads/B/x.txt": 5,
			root + "d/uploads/B/manifest.json.gz": 1}, unbooked: []string{root + "d/uploads/B/x.txt"}, want: whole},
		{name: "a check of its root S3 denies", stored: map[string]int64{ca: 10, nested: 7}, denied: check,
			warns: `⚠️  The budget store doesn't record this deletion of upload "V": S3 denied a listing it needs to tell ` +
				`whether "s3://b/` + nested + `", which the deletion left in its root under the prefix cleaned, is another ` +
				`upload's (list s3://b/` + check + `: api error AccessDenied: Access Denied). Its entries stay open as they are.`},
		{name: "a check that fails otherwise", stored: map[string]int64{ca: 10, nested: 7}, slow: check,
			warns: `⚠️  The budget store doesn't record this deletion of upload "V": checking whether "s3://b/` + nested +
				`", which the deletion left in its root under the prefix cleaned, is another upload's failed: ` +
				`list s3://b/` + check + `: api error SlowDown: Please reduce your request rate. Its entries stay open as they are.`},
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
			if tc.want == nil {
				assert.Empty(t, vs[0].Closes, "V is left out of the record: whether what is left is its own can't be told")
				assert.Contains(t, errOut, tc.warns, "and it says so, naming the root")
				return
			}
			require.Len(t, vs[0].Closes, 1, "%+v", vs[0].Closes)
			got := vs[0].Closes[0]
			assert.Equal(t, tc.want.Whole, got.Whole, "whole")
			if !tc.want.Whole {
				assert.Equal(t, []int64{tc.want.StoredBytes, tc.want.Objects, tc.want.RemainingBytes, tc.want.RemainingObjects},
					[]int64{got.StoredBytes, got.Objects, got.RemainingBytes, got.RemainingObjects}, "deleted, and left")
			}
			assert.NotContains(t, errOut, "doesn't record")
			if len(tc.named) == 0 {
				assert.NotContains(t, errOut, "entry stays open on", "nothing but the copies is named")
				assert.NotContains(t, errOut, "That root also holds", "nor what else the root holds")
				return
			}
			assert.Contains(t, errOut, `⚠️  Budget store: upload "V"'s entry stays open on `+
				counted(len(tc.named), "object", "objects")+" ", "the record says what it keeps the entry open on")
			for _, k := range tc.named {
				assert.Contains(t, errOut, "     - s3://b/"+k+"\n", "and names %s", k)
			}
			assert.Contains(t, errOut, "   `cargoship budget reconcile --apply` keeps the entry open while s3://b/x/y/uploads/V/ "+
				"holds any object, and closes it once nothing is left there.\n", "and what a reconcile needs to close it")
			assert.NotContains(t, errOut, "That root also holds", "the copy is counted")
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
// open as it is, which errs high until the root is empty. When the check of
// the object's root fails, V is left out of the record, with a warning.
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
		warns  string
	}{
		{name: "nothing left there", whole: true},
		{name: "an object in an upload root below the upload's own that holds no manifest", stored: map[string]int64{nested: 7}},
		{name: "an object that is neither a file the manifest records nor a copy of one", stored: map[string]int64{stray: 9}},
		{name: "a check of its root S3 denies", stored: map[string]int64{nested: 7}, denied: check,
			warns: `⚠️  The budget store doesn't record this deletion of upload "V": S3 denied a listing it needs to tell ` +
				`whether "s3://b/` + nested + `", which the deletion left in its root under the prefix cleaned, is another ` +
				`upload's (list s3://b/` + check + `: api error AccessDenied: Access Denied). Its entries stay open as they are.`},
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
			if tc.warns == "" {
				assert.NotContains(t, errOut, "doesn't record")
				return
			}
			assert.Contains(t, errOut, tc.warns, "V is left out of the record, and it says so, naming the root")
		})
	}
}
