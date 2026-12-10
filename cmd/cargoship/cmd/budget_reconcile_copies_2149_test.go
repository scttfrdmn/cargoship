package cmd

import (
	"bytes"
	"context"
	"maps"
	"slices"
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
// x//y/uploads/V/files/<path>. f holds each there, and the manifest.
func resumed2149(t *testing.T, f *fakeBuckets, at time.Time, sizes map[string]int64) *manifest.Manifest {
	t.Helper()
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src"}
	for _, p := range slices.Sorted(maps.Keys(sizes)) {
		key := manifest.UploadKey("x//y", "V", "files/"+p)
		m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + p, S3Key: key, Size: sizes[p]})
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
// them now, as #2147's delete takes them as the upload's: a copy of a file
// the upload stores (manifest.CleanedCopyKey), not nested in an upload root
// below the upload's own, in a root no manifest is in. An object there that
// is no file's copy isn't counted, and an upload whose root there S3 denies
// listing, which may hold copies, is left unmeasured, as one whose manifest
// records a file there is.
func TestListReconcileLocation_CountsTheCopiesAResumeKept(t *testing.T) {
	standard := func(bytes, objects int64) map[string]cost.ListedClass {
		return map[string]cost.ListedClass{"STANDARD": {Bytes: bytes, Objects: objects, Oldest: cleanedAt, Newest: cleanedAt}}
	}
	for _, tc := range []struct {
		name string
		// files are the upload's, by path, and their sizes: a.txt and b.txt
		// when nil.
		files map[string]int64
		// stored is what x/y/uploads/V/ holds, by key below it.
		stored map[string]int64
		denied bool // S3 denies listing x/y/uploads/V/
		want   map[string]cost.ListedClass
		warns  string
	}{
		{name: "the copy of a file the resume stored again", stored: map[string]int64{"files/a.txt": 10},
			want: standard(40, 3)},
		{name: "the copies of both", stored: map[string]int64{"files/a.txt": 10, "files/b.txt": 20}, want: standard(60, 4)},
		{name: "an object there that is no file's copy", stored: map[string]int64{"files/c.txt": 40}, want: standard(30, 2)},
		{name: "a copy in a root another upload's manifest is in",
			stored: map[string]int64{"files/a.txt": 10, "manifest.json.gz": 1}, want: standard(30, 2)},
		{name: "a copy in a root a partial manifest is in",
			stored: map[string]int64{"files/a.txt": 10, "manifest.partial.json.gz": 1}, want: standard(30, 2)},
		{name: "a copy nested in an upload root below the upload's own",
			files:  map[string]int64{"a.txt": 10, "d/uploads/B/x.txt": 5},
			stored: map[string]int64{"files/a.txt": 10, "files/d/uploads/B/x.txt": 5}, want: standard(25, 3)},
		{name: "a root S3 denies listing", denied: true,
			warns: `warning: S3 denied listing the upload's root under the prefix cleaned, "s3://b/x/y/uploads/V/" ` +
				`(list "s3://b/x/y/uploads/V/": api error AccessDenied: Access Denied)` + refusedV},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := tc.files
			if files == nil {
				files = map[string]int64{"a.txt": 10, "b.txt": 20}
			}
			f := &fakeBuckets{pageSize: 1}
			resumed2149(t, f, cleanedAt, files)
			for k, n := range tc.stored {
				f.put("b", "x/y/uploads/V/"+k, n, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			if tc.denied {
				f.deniedPrefixes = map[string]bool{"b/x/y/uploads/V/": true}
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
			assert.Equal(t, map[string]cost.ListedUpload{"V": {Manifest: true, Data: tc.want, Newest: cleanedAt, Unmeasured: unmeasured}}, got)
		})
	}
}

// TestBudgetReconcile_LeavesTheCopiesAResumeKeptBooked pins #2149 in the
// ledger. The resume booked its files and the stopped run's copy it kept
// (#2125), 40 bytes in three objects, and they are all stored. Reconcile
// counted the files alone, and resized the entry to 30 bytes, booking the
// copy deleted, early deletion with it, while it stays billed. The entry
// agrees with the listing now.
func TestBudgetReconcile_LeavesTheCopiesAResumeKeptBooked(t *testing.T) {
	reconcileStore(t)
	at := time.Now().Add(-time.Hour)
	f := &fakeBuckets{pageSize: 1}
	resumed2149(t, f, at, map[string]int64{"a.txt": 10, "b.txt": 20})
	f.put("b", "x/y/uploads/V/files/a.txt", 10, s3types.ObjectStorageClassStandard, at)
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
		StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 40, StoredBytes: 40, Objects: 3,
		Location: "s3://b/x//y"}}, "us-east-1", "V", "p", nil))

	out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
	require.NoError(t, err, out)
	t.Log(out)
	assert.NotContains(t, out, "resized", "the copy is stored")
	assert.NotContains(t, out, "objects deleted")
	assert.Contains(t, out, "Unchanged: 1 entries agree with the listing")
	entries := accrualEntryOf(t, "V")
	require.Len(t, entries, 1, "nothing was closed or opened")
	_, closed := entries[0].ClosedAt()
	assert.False(t, closed)
	assert.Equal(t, int64(40), entries[0].StoredBytes, "the entry keeps the copy")
	assert.Equal(t, int64(3), entries[0].Objects)
}
