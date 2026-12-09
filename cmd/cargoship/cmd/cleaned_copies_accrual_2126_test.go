package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDeletionRecord_CountsTheCopiesAResumeKeptUnderTheCleanedPrefix pins
// #2126 against #2131's record. A resume of a direct upload before #2052 to
// x//j stores each file again under x//j/uploads/U/files/, keeps the stopped
// run's copy under x/j/uploads/U/files/, and books it (#2125): no manifest
// names it. delete and dataset prune take the copies now, and keep a nested
// one (#2125 review B1′) and, prune, the copy of a file a kept version reads.
// The record counted only the files the manifest records there
// (cleanedFilesOf), so it found nothing of the upload left when the copies
// it kept were stored, and closed the entry whole, which errs low. It counts
// the copies the deletion looks for with those files (withCleanedCopies):
// all or none (cleanedFileKeys), and none in a root that holds a manifest
// (#2088 review H1), where the delete keeps them and the resume booked none.
// None it doesn't look for, in a root S3 denies listing or that holds
// nothing (listableCopies). A stub lister, since the emulator stores x//j/k
// and x/j/k at one path.
func TestDeletionRecord_CountsTheCopiesAResumeKeptUnderTheCleanedPrefix(t *testing.T) {
	const (
		a, b, c    = "x//j/uploads/U/files/a.txt", "x//j/uploads/U/files/b.txt", "x//j/uploads/U/files/wp/uploads/2024/c.txt"
		ca, cb, cc = "x/j/uploads/U/files/a.txt", "x/j/uploads/U/files/b.txt", "x/j/uploads/U/files/wp/uploads/2024/c.txt"
		own        = "x//j/uploads/U/manifest.json.gz"
	)
	sizes := map[string]int64{a: 10, b: 20, c: 5, ca: 10, cb: 20, cc: 5}
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name   string
		reason cost.CloseReason
		// besides is what x/j holds beside the copies, and records a key the
		// manifest also records, which x/j holds, 5 bytes.
		besides          map[string]int64
		records          string
		unlisted         bool // the deletion looks for no copy (listableCopies)
		deletes, deleted []string
		want             *cost.AccrualClose // U's close
	}{
		{name: "a delete keeps the nested copy", reason: cost.CloseDelete,
			deletes: []string{a, b, c, ca, cb, own}, deleted: []string{a, b, c, ca, cb, own},
			want: &cost.AccrualClose{StoredBytes: 65, Objects: 5, RemainingBytes: 5, RemainingObjects: 1}},
		{name: "a delete S3 refuses a copy of", reason: cost.CloseDelete,
			deletes: []string{a, b, c, ca, cb, own}, deleted: []string{a, b, c, cb, own},
			want: &cost.AccrualClose{StoredBytes: 55, Objects: 4, RemainingBytes: 15, RemainingObjects: 2}},
		{name: "a prune keeps a file a kept version reads, and its copy", reason: cost.ClosePrune,
			deletes: []string{b, c, cb, own}, deleted: []string{b, c, cb, own},
			want: &cost.AccrualClose{StoredBytes: 45, Objects: 3, RemainingBytes: 25, RemainingObjects: 3}},
		// The delete keeps the copies there, and the resume booked none.
		{name: "a root that holds another upload's manifest", reason: cost.CloseDelete,
			besides: map[string]int64{"x/j/uploads/U/manifest.json.gz": 9},
			deletes: []string{a, b, c, own}, deleted: []string{a, b, c, own}, want: &cost.AccrualClose{Whole: true}},
		{name: "a manifest that records a key it can't count", reason: cost.CloseDelete, records: "x/j/uploads/U/shard-0/chunk-0.tar.zst",
			deletes: []string{a, b, c, ca, cb, own}, deleted: []string{a, b, c, ca, cb, own}, want: &cost.AccrualClose{Whole: true}},
		{name: "a root it doesn't look in", reason: cost.CloseDelete, unlisted: true,
			deletes: []string{a, b, c, own}, deleted: []string{a, b, c, own}, want: &cost.AccrualClose{Whole: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "U", Bucket: "b", Prefix: "x//j", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: a, Size: 10}, {Path: "/src/b.txt", S3Key: b, Size: 20},
					{Path: "/src/wp/uploads/2024/c.txt", S3Key: c, Size: 5}}}
			f := &fakeBuckets{pageSize: 1}
			for k, n := range sizes {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, at)
			}
			if tc.records != "" {
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/d.txt", S3Key: tc.records, Size: 5})
				f.put("b", tc.records, 5, s3types.ObjectStorageClassStandard, at)
			}
			for k, n := range tc.besides {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, at)
			}
			storeManifest2095(t, f, own, m)
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			// As the resume books them: the files, and the copies it kept.
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "U", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 70, StoredBytes: 70, Objects: 6,
				Location: "s3://b/x//j"}}, "us-east-1", "U", "p", nil))

			copies := map[string]bool{ca: false, cb: false, cc: true}
			if tc.unlisted {
				copies = nil
			}
			var out, errW bytes.Buffer
			rec := listBeforeDeletion(context.Background(), &errW, f, "b", tc.reason, []uploadAt{{prefix: "x//j", id: "U"}}, tc.deletes,
				withCleanedCopies(cleanedFilesOf("x//j", m), "x//j", copies, m))
			require.NotNil(t, rec, errW.String())
			removeObjects(f, "b", tc.deleted)
			rec.record(context.Background(), &out, &errW, tc.deleted)
			t.Log(out.String(), errW.String())

			es := accrualEntryOf(t, "U")
			require.Len(t, es, 1)
			require.Len(t, es[0].Closes, 1, "%+v", es[0].Closes)
			got := es[0].Closes[0]
			assert.Equal(t, tc.want.Whole, got.Whole, "whole")
			assert.Equal(t, []int64{tc.want.StoredBytes, tc.want.Objects, tc.want.RemainingBytes, tc.want.RemainingObjects},
				[]int64{got.StoredBytes, got.Objects, got.RemainingBytes, got.RemainingObjects}, "deleted, and left")
		})
	}
}
