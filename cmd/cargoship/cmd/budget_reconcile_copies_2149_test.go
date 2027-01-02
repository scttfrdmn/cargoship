package cmd

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// resumed2149 is upload V, a direct upload before #2052 to x//y that a
// resume with #2052 finished: its manifest records each of its files, of
// sizes, where the resume stored it, under the prefix as typed, at
// x//y/uploads/V/files/<path>, but those of cleaned, which the stopped run
// stored under the prefix cleaned, at x/y/uploads/V/files/<path>, and the
// resume kept there (#2103). f holds each where it is recorded, and the
// manifest.
func resumed2149(t *testing.T, f *fakeBuckets, at time.Time, sizes map[string]int64, cleaned ...string) *manifest.Manifest {
	t.Helper()
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src"}
	for _, p := range slices.Sorted(maps.Keys(sizes)) {
		key := manifest.UploadKey("x//y", "V", "files/"+p)
		if slices.Contains(cleaned, p) {
			key = manifest.UploadKey("x/y", "V", "files/"+p)
		}
		m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + p, S3Key: key, Size: sizes[p], ObjectETag: "e", Mode: new(uint32(0o644))})
		f.put("b", key, sizes[p], s3types.ObjectStorageClassStandard, at)
	}
	storeManifest2095(t, f, "x//y/uploads/V/manifest.json.gz", m)
	return m
}

// TestListReconcileLocation_CountsTheCopiesAResumeKept pins #2149. A direct
// upload before #2052 to x//y that stopped left its files under the prefix
// cleaned, at x/y/uploads/V/files/…. A resume with #2052 stores each again
// at x//y/uploads/V/files/…, keeps the stopped run's copy of each, since a
// store can hold the two keys as one object, and books the copies (#2125).
// The manifest records the files as typed, so reconcile's pass over the
// prefix cleaned found no file of it to count there, and left the copies
// out: the resize booked them deleted while they stay billed. It counts
// them now, as the resume booked them: a copy of a file the upload stores
// (manifest.CleanedCopyKey), in a root no manifest is in. An upload whose
// root there S3 denies listing, which may hold copies, is left unmeasured,
// as one whose manifest records a file there is. #2160: so is one whose root
// there holds an object that is no file's copy, which the resume deletes
// when it can check its roots.
//
// #2157 review, M1: a copy nested in an upload root below the upload's own
// was left out, as #2147's delete keeps it. The resume books a copy of its
// file in any root that holds no manifest (cleanedLeftovers' sharedLeft), so
// the resize booked it deleted while it stays billed. It is counted when its
// own root holds none, as the resume asks (StoredUploads.Holding), and its
// upload is left unmeasured when S3 denies that check.
func TestListReconcileLocation_CountsTheCopiesAResumeKept(t *testing.T) {
	standard := func(bytes, objects int64) map[string]cost.ListedClass {
		return map[string]cost.ListedClass{"STANDARD": {Bytes: bytes, Objects: objects, Oldest: cleanedAt, Newest: cleanedAt}}
	}
	nested := map[string]int64{"a.txt": 10, "d/uploads/B/x.txt": 5}
	for _, tc := range []struct {
		name string
		// files are the upload's, by path, and their sizes: a.txt and b.txt
		// when nil. The manifest records those of cleaned under the prefix
		// cleaned, the rest under the prefix as typed.
		files   map[string]int64
		cleaned []string
		// stored is what x/y/uploads/V/ holds besides, by key below it.
		stored map[string]int64
		denied string // a prefix below x/y/uploads/V/ S3 denies listing, "." for that root
		want   map[string]cost.ListedClass
		warns  string
	}{
		{name: "the copy of a file the resume stored again", stored: map[string]int64{"files/a.txt": 10},
			want: standard(40, 3)},
		{name: "the copies of both", stored: map[string]int64{"files/a.txt": 10, "files/b.txt": 20}, want: standard(60, 4)},
		// #2160: one a resume may have kept and booked, or not, which holds
		// the upload.
		{name: "an object there that is no file's copy", stored: map[string]int64{"files/c.txt": 40},
			warns: strayV("x/y/uploads/V/files/c.txt", "")},
		// #2801: a root that holds an object named like a manifest holds the
		// upload: no name tells whose the objects there are.
		{name: "a copy in a root another upload's manifest is in",
			stored: map[string]int64{"files/a.txt": 10, "manifest.json.gz": 1}, warns: "warning: " + namedRootV + refusedV},
		{name: "a copy in a root a partial manifest is in",
			stored: map[string]int64{"files/a.txt": 10, "manifest.partial.json.gz": 1}, warns: "warning: " + namedRootV + refusedV},
		{name: "a copy nested in an upload root below the upload's own that holds no manifest", files: nested,
			stored: map[string]int64{"files/a.txt": 10, "files/d/uploads/B/x.txt": 5}, want: standard(30, 4)},
		// #2806: an object named like a manifest in that root may be
		// another upload's, or planted, so it holds the upload, where it took
		// the copy for that other upload's by the name alone.
		{name: "a copy nested in an upload root below the upload's own that holds a manifest", files: nested,
			stored: map[string]int64{"files/a.txt": 10, "files/d/uploads/B/x.txt": 5, "files/d/uploads/B/manifest.json.gz": 1},
			warns:  namedV("x/y/uploads/V/files/d/uploads/B/manifest.json.gz", "x/y/uploads/V/files/d/uploads/B/", 1)},
		{name: "a copy nested in an upload root S3 denies checking for a manifest", files: nested,
			stored: map[string]int64{"files/a.txt": 10, "files/d/uploads/B/x.txt": 5}, denied: "files/d/uploads/B/manifest.",
			warns: `warning: S3 denied a listing reconcile needs to tell whether the copy ` +
				`"s3://b/x/y/uploads/V/files/d/uploads/B/x.txt" is another upload's, in an upload root below the upload's own ` +
				`under the prefix cleaned (list s3://b/x/y/uploads/V/files/d/uploads/B/manifest.: api error AccessDenied: Access Denied)` +
				refusedV},
		{name: "files under both roots (#2103), and copies of those under the prefix as typed",
			files: map[string]int64{"a.txt": 10, "b.txt": 20, "d/uploads/B/x.txt": 5}, cleaned: []string{"a.txt"},
			stored: map[string]int64{"files/b.txt": 20, "files/d/uploads/B/x.txt": 5}, want: standard(60, 5)},
		{name: "a root S3 denies listing", denied: ".", warns: deniedXY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := tc.files
			if files == nil {
				files = map[string]int64{"a.txt": 10, "b.txt": 20}
			}
			f := &fakeBuckets{pageSize: 1}
			resumed2149(t, f, cleanedAt, files, tc.cleaned...)
			for k, n := range tc.stored {
				f.put("b", "x/y/uploads/V/"+k, n, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			if tc.denied != "" {
				f.deniedPrefixes = map[string]bool{"b/x/y/uploads/V/" + strings.TrimPrefix(tc.denied, "."): true}
			}

			var warned bytes.Buffer
			got, missing, err := listReconcileLocation(context.Background(), f, "b", "x//y", &warned)
			require.NoError(t, err)
			assert.False(t, missing)
			assert.Equal(t, tc.warns, warned.String())
			unmeasured := ""
			if tc.warns != "" {
				unmeasured = unmeasuredXY
			}
			assert.Equal(t, map[string]cost.ListedUpload{"V": {Manifest: true, Data: tc.want, Newest: cleanedAt, Unmeasured: unmeasured}}, withoutSmall(t, got))
		})
	}
}

// TestBudgetReconcile_LeavesTheCopiesAResumeKeptBooked pins #2149 in the
// ledger. The resume booked its files and the stopped run's copy it kept
// (#2125), 40 bytes in three objects, and they are all stored. Reconcile
// counted the files alone, and resized the entry to 30 bytes, booking the
// copy deleted, early deletion with it, while it stays billed. The entry
// agrees with the listing now.
//
// #2157 review, M1: so does one whose copy is nested in an upload root below
// the upload's own that holds no manifest, as a file under a source
// directory named uploads/ is. The resume booked 30 bytes in four objects,
// and reconcile resized the entry to 25 bytes in three, "5 B in 1 objects
// deleted".
func TestBudgetReconcile_LeavesTheCopiesAResumeKeptBooked(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]int64 // the upload's, each copied under the prefix cleaned
		// bytes and objects are what the resume booked: the files and the copies.
		bytes, objects int64
	}{
		{name: "the copy of a file", files: map[string]int64{"a.txt": 10, "b.txt": 20}, bytes: 40, objects: 3},
		{name: "a copy nested in an upload root below the upload's own",
			files: map[string]int64{"a.txt": 10, "wp/uploads/2024/x.jpg": 5}, bytes: 30, objects: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-time.Hour)
			f := &fakeBuckets{pageSize: 1}
			resumed2149(t, f, at, tc.files)
			f.put("b", "x/y/uploads/V/files/a.txt", 10, s3types.ObjectStorageClassStandard, at)
			for p, n := range tc.files {
				if strings.Contains(p, "/uploads/") {
					f.put("b", "x/y/uploads/V/files/"+p, n, s3types.ObjectStorageClassStandard, at)
				}
			}
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: tc.bytes, StoredBytes: tc.bytes, Objects: tc.objects,
				Location: "s3://b/x//y"}}, "us-east-1", "V", "p", nil))

			out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
			require.NoError(t, err, out)
			t.Log(out)
			assert.NotContains(t, out, "resized", "the copies are stored")
			assert.NotContains(t, out, "objects deleted")
			assert.Contains(t, out, "Unchanged: 1 entries agree with the listing")
			entries := accrualEntryOf(t, "V")
			require.Len(t, entries, 1, "nothing was closed or opened")
			_, closed := entries[0].ClosedAt()
			assert.False(t, closed)
			assert.Equal(t, tc.bytes, entries[0].StoredBytes, "the entry keeps the copies")
			assert.Equal(t, tc.objects, entries[0].Objects)
		})
	}
}
