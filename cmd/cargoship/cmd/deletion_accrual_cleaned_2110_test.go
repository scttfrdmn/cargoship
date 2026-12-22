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

// removeObjects deletes keys from f's bucket, as S3 does once it confirms a
// delete of them.
func removeObjects(f *fakeBuckets, bucket string, keys []string) {
	f.objects[bucket] = slices.DeleteFunc(f.objects[bucket], func(o s3types.Object) bool { return slices.Contains(keys, aws.ToString(o.Key)) })
}

// TestDeletionRecord_ARootUnderTheCleanedPrefixItCantListLeavesThatUploadOut
// pins #2131 review, gap 3, with aff52d6's probe: a prune of V, a direct
// upload before #2052 whose files under x/y it keeps, and W, stored since,
// whose one file it deletes, by a role S3 refuses a listing of V's root under
// the prefix cleaned. That root was listed with the others, in one listing,
// so its refusal dropped the whole record, W's too, which main never listed.
// It is listed on its own now, and leaves V alone out of the record, warned
// of, before the deletion or after it.
func TestDeletionRecord_ARootUnderTheCleanedPrefixItCantListLeavesThatUploadOut(t *testing.T) {
	const (
		a, b = "x/y/uploads/V/files/a.txt", "x/y/uploads/V/files/b.txt"
		v, w = "x//y/uploads/V/manifest.json.gz", "x//y/uploads/W/manifest.json.gz"
		wf   = "x//y/uploads/W/files/w.txt"
	)
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name   string
		before bool // S3 refuses the listing before the deletion; else only the one after
	}{
		{name: "refused before the deletion", before: true},
		{name: "refused after it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			mv := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: a, Size: 10}, {Path: "/src/b.txt", S3Key: b, Size: 20}}}
			mw := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "W", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/w.txt", S3Key: wf, Size: 7}}}
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			f.put("b", a, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", b, 20, s3types.ObjectStorageClassStandard, at)
			f.put("b", wf, 7, s3types.ObjectStorageClassStandard, at)
			storeManifest2095(t, f, v, mv)
			storeManifest2095(t, f, w, mw)
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			for id, n := range map[string]int64{"V": 30, "W": 7} {
				objects := int64(2)
				if id == "W" {
					objects = 1
				}
				require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), id, []cost.ClassUsage{{
					StorageClass: cargoconfig.StorageClassStandard, SizeBytes: n, StoredBytes: n, Objects: objects,
					Location: "s3://b/x//y"}}, "us-east-1", id, "p", nil))
			}

			if tc.before {
				f.deniedPrefixes["b/x/y/uploads/V/"] = true
			}
			deleted := []string{v, w, wf}
			var out, errW bytes.Buffer
			rec := listBeforeDeletion(context.Background(), &errW, f, "b", cost.ClosePrune,
				[]uploadAt{{prefix: "x//y", id: "V"}, {prefix: "x//y", id: "W"}}, deleted, cleanedFilesOf("x//y", mv, mw))
			require.NotNil(t, rec, errW.String())
			removeObjects(f, "b", deleted)
			f.deniedPrefixes["b/x/y/uploads/V/"] = true
			rec.record(context.Background(), &out, &errW, deleted)
			t.Log(out.String(), errW.String())

			ws := accrualEntryOf(t, "W")
			require.Len(t, ws, 1)
			require.Len(t, ws[0].Closes, 1, "W's deletion is recorded")
			assert.True(t, ws[0].Closes[0].Whole)
			vs := accrualEntryOf(t, "V")
			require.Len(t, vs, 1)
			assert.Empty(t, vs[0].Closes, "V is left out: what is left of it can't be listed")
			assert.Contains(t, errW.String(), `upload "V"`, "it is named")
			assert.Contains(t, errW.String(), `"s3://b/x/y/uploads/V/"`, "with the root it can't list")
			assert.NotContains(t, errW.String(), `upload "W"`)
		})
	}
}

// TestDeletionRecord_CountsADirectUploadsFilesUnderTheCleanedPrefix pins
// #2110, item 1. A direct upload before #2052 to x//y stored its manifest at
// x//y/uploads/V/ and its files at x/y/uploads/V/files/…, under the prefix
// path.Join cleaned, and delete and dataset prune delete them there (#2088).
// What a deletion records in the budget store counted only the objects under
// the upload's roots, as `budget reconcile` did before #2106, so it saw none
// of those files:
//   - a delete S3 refused one file of keeps the manifest, so it found nothing
//     of V deleted, and V's entry accrued on the file deleted too;
//   - a prune S3 refused a file of, or one that kept every file another
//     manifest there names, deleted the manifest, so it found nothing of V
//     left, and closed the entry whole, though those files are stored, which
//     errs low.
//
// It counts them as `budget reconcile` does now (cleanedFileKeys): all of an
// upload's files there or none, and none in a root that holds a manifest,
// another upload's (#2088 review, H1). A stub lister, since the emulator
// stored x//y/k and x/y/k at one path before v0.136.0 (#2142).
func TestDeletionRecord_CountsADirectUploadsFilesUnderTheCleanedPrefix(t *testing.T) {
	const (
		a, b = "x/y/uploads/V/files/a.txt", "x/y/uploads/V/files/b.txt"
		own  = "x//y/uploads/V/manifest.json.gz"
	)
	at := time.Now().Add(-time.Hour)
	partial := &cost.AccrualClose{StoredBytes: 10, Objects: 1, RemainingBytes: 20, RemainingObjects: 1}
	for _, tc := range []struct {
		name   string
		reason cost.CloseReason
		// besides is what x/y holds beside the files the manifest records.
		besides map[string]int64
		// records is a key the manifest also records, which x/y holds, 5 bytes.
		records string
		// deletes is what the deletion sets out to delete, and deleted what S3
		// confirms deleted of it.
		deletes, deleted []string
		want             *cost.AccrualClose // V's close; nil: none
	}{
		{name: "a delete S3 refuses a file of", reason: cost.CloseDelete,
			deletes: []string{a, b, own}, deleted: []string{a}, want: partial},
		{name: "a prune S3 refuses a file of, deleting the manifest", reason: cost.ClosePrune,
			deletes: []string{a, b, own}, deleted: []string{a, own}, want: partial},
		// None of the files is in what it deletes (keysNotNamedBy, #1022),
		// and their root is listed all the same.
		{name: "a prune that keeps every file, which another manifest here names", reason: cost.ClosePrune,
			deletes: []string{own}, deleted: []string{own}},
		{name: "a whole delete", reason: cost.CloseDelete,
			deletes: []string{a, b, own}, deleted: []string{a, b, own}, want: &cost.AccrualClose{Whole: true}},
		{name: "a root that holds another upload's manifest", reason: cost.CloseDelete, besides: map[string]int64{"x/y/uploads/V/manifest.json.gz": 9},
			deletes: []string{own}, deleted: []string{own}, want: &cost.AccrualClose{Whole: true}},
		{name: "a manifest that records a key it can't count", reason: cost.CloseDelete, records: "x/y/uploads/V/shard-0/chunk-0.tar.zst",
			deletes: []string{a, b, own}, deleted: []string{a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: a, Size: 10}, {Path: "/src/b.txt", S3Key: b, Size: 20}}}
			f := &fakeBuckets{pageSize: 1}
			f.put("b", a, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", b, 20, s3types.ObjectStorageClassStandard, at)
			if tc.records != "" {
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/c.txt", S3Key: tc.records, Size: 5})
				f.put("b", tc.records, 5, s3types.ObjectStorageClassStandard, at)
			}
			for k, n := range tc.besides {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, at)
			}
			storeManifest2095(t, f, own, m)
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 30, StoredBytes: 30, Objects: 2,
				Location: "s3://b/x//y"}}, "us-east-1", "V", "p", nil))

			var out, errW bytes.Buffer
			rec := listBeforeDeletion(context.Background(), &errW, f, "b", tc.reason, []uploadAt{{prefix: "x//y", id: "V"}}, tc.deletes,
				cleanedFilesOf("x//y", m))
			require.NotNil(t, rec, errW.String())
			removeObjects(f, "b", tc.deleted)
			rec.record(context.Background(), &out, &errW, tc.deleted)
			t.Log(out.String(), errW.String())

			es := accrualEntryOf(t, "V")
			require.Len(t, es, 1)
			if tc.want == nil {
				assert.Empty(t, es[0].Closes, "it stays open")
				return
			}
			require.Len(t, es[0].Closes, 1, "%+v", es[0].Closes)
			c := es[0].Closes[0]
			assert.Equal(t, tc.want.Whole, c.Whole, "whole")
			assert.Equal(t, []int64{tc.want.StoredBytes, tc.want.Objects, tc.want.RemainingBytes, tc.want.RemainingObjects},
				[]int64{c.StoredBytes, c.Objects, c.RemainingBytes, c.RemainingObjects}, "deleted, and left")
		})
	}
}
