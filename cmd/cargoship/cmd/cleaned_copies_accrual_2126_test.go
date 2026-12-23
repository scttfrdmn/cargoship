package cmd

import (
	"bytes"
	"context"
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
// None in a root that holds nothing, where the deletion looks for none
// (listableCopies). #2147 review, M1: those in a root S3 denies listing,
// which the deletion leaves, are counted too, so the record lists their
// upload's root there, and leaves the upload out when S3 denies that, saying
// so. Left out of the count, the deletion closed the entry whole while they
// stay stored. A stub lister, since the emulator stored x//j/k and x/j/k at
// one path before v0.136.0 (#2142).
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
		besides map[string]int64
		records string
		// copies is where the copies are: "" stored, "none" not, and
		// "denied" in a root S3 denies listing, and their upload's root
		// under x/j with it.
		copies           string
		deletes, deleted []string
		want             *cost.AccrualClose // U's close, or nil for none: U is left out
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
		// #2165, also noted: the nested copy is in an upload root below U's
		// that holds a manifest, which may be that upload's: the delete keeps
		// it. #2821: the resume books it, and the object named like a
		// manifest, as no name tells whose they are (keptHeld), so the record
		// counts both as left, by the sweep's rule. The entry here is booked
		// as a resume before #2821 booked it, without the manifest, so the
		// close records the deletion short by its 9 B (#2163 review, N2).
		{name: "a nested copy in a root that holds a manifest", reason: cost.CloseDelete,
			besides: map[string]int64{"x/j/uploads/U/files/wp/uploads/2024/manifest.json.gz": 9},
			deletes: []string{a, b, c, ca, cb, own}, deleted: []string{a, b, c, ca, cb, own},
			want: &cost.AccrualClose{StoredBytes: 56, Objects: 4, RemainingBytes: 14, RemainingObjects: 2}},
		{name: "a manifest that records a key it can't count", reason: cost.CloseDelete, records: "x/j/uploads/U/shard-0/chunk-0.tar.zst",
			deletes: []string{a, b, c, ca, cb, own}, deleted: []string{a, b, c, ca, cb, own}, want: &cost.AccrualClose{Whole: true}},
		{name: "a root that holds none of them", reason: cost.CloseDelete, copies: "none",
			deletes: []string{a, b, c, own}, deleted: []string{a, b, c, own}, want: &cost.AccrualClose{Whole: true}},
		{name: "a root S3 denies listing", reason: cost.CloseDelete, copies: "denied",
			deletes: []string{a, b, c, own}, deleted: []string{a, b, c, own}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "U", Bucket: "b", Prefix: "x//j", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: a, Size: 10}, {Path: "/src/b.txt", S3Key: b, Size: 20},
					{Path: "/src/wp/uploads/2024/c.txt", S3Key: c, Size: 5}}}
			f := &fakeBuckets{pageSize: 1}
			for k, n := range sizes {
				if strings.HasPrefix(k, "x/j/") && tc.copies == "none" {
					continue
				}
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

			if tc.copies == "denied" {
				f.deniedPrefixes = map[string]bool{"b/x/j/uploads/U/files/": true, "b/x/j/uploads/U/": true}
			}
			found, err := listableCopies(context.Background(), f, "b", "x//j", uploadCleanedCopies(m, "x//j"))
			require.NoError(t, err)
			var out, errW bytes.Buffer
			rec := listBeforeDeletion(context.Background(), &errW, f, "b", tc.reason, []uploadAt{{prefix: "x//j", id: "U"}}, tc.deletes,
				withCleanedCopies(cleanedFilesOf("x//j", m), "x//j", found, m))
			require.NotNil(t, rec, errW.String())
			removeObjects(f, "b", tc.deleted)
			rec.record(context.Background(), &out, &errW, tc.deleted)
			t.Log(out.String(), errW.String())

			es := accrualEntryOf(t, "U")
			require.Len(t, es, 1)
			if tc.want == nil {
				assert.Empty(t, es[0].Closes, "U is left out of the record: what is left of it can't be listed")
				assert.Contains(t, errW.String(), `The budget store doesn't record this deletion of upload "U"`, "and it says so")
				return
			}
			require.Len(t, es[0].Closes, 1, "%+v", es[0].Closes)
			got := es[0].Closes[0]
			assert.Equal(t, tc.want.Whole, got.Whole, "whole")
			assert.Equal(t, []int64{tc.want.StoredBytes, tc.want.Objects, tc.want.RemainingBytes, tc.want.RemainingObjects},
				[]int64{got.StoredBytes, got.Objects, got.RemainingBytes, got.RemainingObjects}, "deleted, and left")
		})
	}
}
