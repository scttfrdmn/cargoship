package cmd

import (
	"bytes"
	"context"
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

// TestDeletionRecord_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned
// pins #2163. A resume with #2052 of a direct upload before it under x//j
// sweeps x/j/uploads/U/files/, where the stopped run stored its files
// (#2111), by the rule manifest.CleanedLeftoverOf gives. It keeps and books an
// object there in an upload root below the upload's own that holds no
// manifest (keptNested), and keeps one it can't check the roots of
// (keptUnchecked). A delete or prune keeps them: one may be another upload's.
// Its record counted under the prefix cleaned only the files the manifest
// records and their copies (withCleanedCopies), so it found nothing of the
// upload left, and closed its entry whole while they stay billed, which errs
// low. It counts by the sweep's rule now what the deletion left there: an
// object the rule calls nested, or free, one that is neither a file the
// manifest records nor a copy of one, which a resume may have kept and
// booked, keeps the entry open on it, and is named. One in a root that holds
// a manifest is that upload's, and one with a "." segment, or beside files/,
// is no object the sweep looks at: neither is counted. When the check of a
// root fails, the upload is left out of the record, its entry open as it is,
// with a warning naming the root, as reconcile holds it.
func TestDeletionRecord_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned(t *testing.T) {
	const (
		a, b   = "x//j/uploads/U/files/a.txt", "x//j/uploads/U/files/b.txt"
		own    = "x//j/uploads/U/manifest.json.gz"
		root   = "x/j/uploads/U/files/"
		nested = root + "wp/uploads/2024/old.jpg"
		stray  = root + "gone.txt"
		check  = root + "wp/uploads/2024/manifest."
	)
	at := time.Now().Add(-time.Hour)
	whole := &cost.AccrualClose{Whole: true}
	left := func(deleted, deletedObjects, bytes, objects int64) *cost.AccrualClose {
		return &cost.AccrualClose{StoredBytes: deleted, Objects: deletedObjects, RemainingBytes: bytes, RemainingObjects: objects}
	}
	for _, tc := range []struct {
		name   string
		reason cost.CloseReason
		// stored is what x/j holds, by key; the upload's files, a.txt (10)
		// and b.txt (20), are under x//j.
		stored map[string]int64
		denied string // a prefix S3 denies listing
		slow   string // one it fails a listing of with SlowDown
		want   *cost.AccrualClose
		named  []string // what the record says the entry stays open on
		// others is what else it names in U's root there, which it doesn't
		// count, and which the resume didn't book (#2163 review, N1).
		others []string
		warns  string // what it says when it leaves U out (want nil)
	}{
		{name: "nothing kept there", reason: cost.CloseDelete, want: whole},
		{name: "an object in an upload root below the upload's own that holds no manifest", reason: cost.CloseDelete,
			stored: map[string]int64{nested: 7}, want: left(30, 2, 7, 1), named: []string{nested}},
		{name: "the same, pruned", reason: cost.ClosePrune, stored: map[string]int64{nested: 7}, want: left(30, 2, 7, 1),
			named: []string{nested}},
		{name: "an object that is neither a file the manifest records nor a copy of one", reason: cost.CloseDelete,
			stored: map[string]int64{stray: 9}, want: left(30, 2, 9, 1), named: []string{stray}},
		{name: "both", reason: cost.CloseDelete, stored: map[string]int64{nested: 7, stray: 9}, want: left(30, 2, 16, 2),
			named: []string{stray, nested}},
		{name: "a copy it deletes, and a nested object", reason: cost.CloseDelete,
			stored: map[string]int64{root + "a.txt": 10, nested: 7}, want: left(40, 3, 7, 1), named: []string{nested}},
		// #2821: the resume books what it keeps in a root that holds an
		// object named like a manifest, as no name tells whose it is, so the
		// record counts it as left, by the sweep's rule.
		{name: "an object in an upload root below the upload's own that holds a manifest", reason: cost.CloseDelete,
			stored: map[string]int64{root + "d/uploads/B/x.txt": 5, root + "d/uploads/B/manifest.json.gz": 1},
			want:   left(30, 2, 6, 2), named: []string{root + "d/uploads/B/manifest.json.gz", root + "d/uploads/B/x.txt"}},
		{name: "in a root that holds a manifest, pruned", reason: cost.ClosePrune,
			stored: map[string]int64{root + "d/uploads/B/x.txt": 5, root + "d/uploads/B/manifest.json.gz": 1},
			want:   left(30, 2, 6, 2), named: []string{root + "d/uploads/B/manifest.json.gz", root + "d/uploads/B/x.txt"}},
		{name: "an object with a . segment there, and one beside files/", reason: cost.CloseDelete,
			stored: map[string]int64{root + "./f.txt": 3, "x/j/uploads/U/g.txt": 3}, want: whole},
		// #2163 review, N1: reconcile holds the entry while anything is in
		// the root, so the record names what it doesn't count there too.
		{name: "a nested object, and objects there it doesn't count", reason: cost.CloseDelete,
			stored: map[string]int64{nested: 7, "x/j/uploads/U/g.txt": 3, root + "d/uploads/B/x.txt": 5,
				root + "d/uploads/B/manifest.json.gz": 1},
			want: left(30, 2, 13, 3), named: []string{root + "d/uploads/B/manifest.json.gz", root + "d/uploads/B/x.txt", nested},
			others: []string{"x/j/uploads/U/g.txt"}},
		{name: "a check of its root S3 denies", reason: cost.CloseDelete, stored: map[string]int64{nested: 7}, denied: check,
			warns: `⚠️  The budget store doesn't record this deletion of upload "U": S3 denied a listing it needs to tell ` +
				`whether "s3://b/` + nested + `", which the deletion left in its root under the prefix cleaned, is another ` +
				`upload's (list s3://b/` + check + `: api error AccessDenied: Access Denied). Its entries stay open as they are.`},
		{name: "a check that fails otherwise", reason: cost.ClosePrune, stored: map[string]int64{nested: 7}, slow: check,
			warns: `⚠️  The budget store doesn't record this deletion of upload "U": checking whether "s3://b/` + nested +
				`", which the deletion left in its root under the prefix cleaned, is another upload's failed: ` +
				`list s3://b/` + check + `: api error SlowDown: Please reduce your request rate. Its entries stay open as they are.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "U", Bucket: "b", Prefix: "x//j", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: a, Size: 10}, {Path: "/src/b.txt", S3Key: b, Size: 20}}}
			f := &fakeBuckets{pageSize: 1}
			f.put("b", a, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", b, 20, s3types.ObjectStorageClassStandard, at)
			deletes := []string{a, b, own}
			booked, objects := int64(30), int64(2)
			for k, n := range tc.stored {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, at)
				if k == root+"a.txt" {
					deletes = append(deletes, k)
				}
				if !slices.Contains(tc.others, k) { // #2821: one named like a manifest too
					booked, objects = booked+n, objects+1
				}
			}
			storeManifest2095(t, f, own, m)
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			// As the resume books them: the files, and what it kept.
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "U", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: booked, StoredBytes: booked, Objects: objects,
				Location: "s3://b/x//j"}}, "us-east-1", "U", "p", nil))
			if tc.denied != "" {
				f.deniedPrefixes = map[string]bool{"b/" + tc.denied: true}
			}
			var c reconcileClient = f
			if tc.slow != "" {
				c = slowDownAt2160{fakeBuckets: f, prefix: tc.slow}
			}

			found, err := listableCopies(context.Background(), c, "b", "x//j", uploadCleanedCopies(m, "x//j"))
			require.NoError(t, err)
			var out, errW bytes.Buffer
			rec := listBeforeDeletion(context.Background(), &errW, c, "b", tc.reason, []uploadAt{{prefix: "x//j", id: "U"}}, deletes,
				withCleanedCopies(cleanedFilesOf("x//j", m), "x//j", found, m))
			require.NotNil(t, rec, errW.String())
			removeObjects(f, "b", deletes)
			rec.record(context.Background(), &out, &errW, deletes)
			t.Log(out.String(), errW.String())

			es := accrualEntryOf(t, "U")
			require.Len(t, es, 1)
			if tc.want == nil {
				assert.Empty(t, es[0].Closes, "U is left out of the record: whether what is left is its own can't be told")
				assert.Contains(t, errW.String(), tc.warns, "and it says so, naming the root")
				return
			}
			require.Len(t, es[0].Closes, 1, "%+v", es[0].Closes)
			got := es[0].Closes[0]
			assert.Equal(t, tc.want.Whole, got.Whole, "whole")
			assert.Equal(t, []int64{tc.want.StoredBytes, tc.want.Objects, tc.want.RemainingBytes, tc.want.RemainingObjects},
				[]int64{got.StoredBytes, got.Objects, got.RemainingBytes, got.RemainingObjects}, "deleted, and left")
			if len(tc.named) == 0 {
				assert.NotContains(t, errW.String(), "entry stays open on", "nothing kept is named")
				return
			}
			assert.Contains(t, errW.String(), `⚠️  Budget store: upload "U"'s entry stays open on `+
				counted(len(tc.named), "object", "objects")+" ", "the record says what it keeps the entry open on")
			for _, k := range tc.named {
				assert.Contains(t, errW.String(), "     - s3://b/"+k+"\n", "and names %s", k)
			}
			// #2163 review, N1: removing them isn't enough while anything
			// else is in the upload's root there, which reconcile holds the
			// entry on.
			assert.Contains(t, errW.String(), "(on a versioned bucket, each of their versions):\n",
				"the record says how to remove them, not that a reconcile then closes the entry")
			assert.Contains(t, errW.String(), "   `cargoship budget reconcile --apply` keeps the entry open while s3://b/x/j/uploads/U/ "+
				"holds any object, and closes it once nothing is left there.\n", "and what a reconcile needs to close it")
			if len(tc.others) == 0 {
				assert.NotContains(t, errW.String(), "That root also holds", "nothing else is in the root")
				return
			}
			assert.Contains(t, errW.String(), "   That root also holds "+counted(len(tc.others), "object", "objects")+
				" that the record doesn't count as this upload's, so the entry stays open until they are gone too. While "+
				"another upload's manifest is in that root, it stays open, which errs high:\n", "it says what else holds the entry")
			for _, k := range tc.others {
				assert.Contains(t, errW.String(), "     - s3://b/"+k+"\n", "and names %s", k)
			}
		})
	}
}
