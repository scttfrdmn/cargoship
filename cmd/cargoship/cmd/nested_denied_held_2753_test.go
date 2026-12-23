package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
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

// TestBudgetReconcile_AnUploadWithOnlyADeniedNestedUploadsObjectsIsntHeld
// pins #2753. A's root under s3://b/nest holds no object of A's own, only
// those of B, an upload nested there whose location, another project's, S3
// denies the run. The listing left A unmeasured there all the same, so it
// held A (ListedUpload.Held): it was named as stored under s3://b/nest,
// where its entries elsewhere might have moved, counted among the uploads
// listed there, and recorded there in the listing record, which bounds a
// later move. B's objects are B's, as when B's location is listed, so the
// listing finds nothing of A's there now, and keeps them apart as B's
// (Nested). A's entries are still held while S3 denies a location, as any
// entry closed as gone is (ReconcileUnlisted, #1969), and closed once a run
// lists it.
func TestBudgetReconcile_AnUploadWithOnlyADeniedNestedUploadsObjectsIsntHeld(t *testing.T) {
	const ia, std = s3types.ObjectStorageClassStandardIa, s3types.ObjectStorageClassStandard
	const other = "20261221-dddddddddddddddd" // an upload of p's at s3://b/nest, so the run lists it
	for _, tc := range []struct {
		name string
		at   string // where A's entry is recorded
	}{
		{name: "A's entry elsewhere", at: "s3://b/elsewhere"},
		{name: "A's entry at the location", at: "s3://b/nest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := listingRecordOf(reconcileStore(t))
			recordUploadAt(t, "p", outer2687, tc.at, cargoconfig.StorageClassStandardIA, 100, 1)
			recordUploadAt(t, "p", other, "s3://b/nest", cargoconfig.StorageClassStandardIA, 50, 1)
			recordUploadAt(t, "q", inner2687, "s3://b/"+nested2687, cargoconfig.StorageClassStandardIA, 200, 1)
			written := time.Now().Add(-time.Hour)
			f := &fakeBuckets{pageSize: 1000, deniedUnder: []string{"b/" + nested2687 + "/"}}
			f.put("b", "nest/uploads/"+other+"/shard-0/chunk-0.tar.zst", 50, ia, written)
			f.put("b", "nest/uploads/"+other+"/manifest.json.gz", 10, std, written)
			f.put("b", nested2687+"/uploads/"+inner2687+"/shard-0/chunk-0.tar.zst", 200, ia, written)
			f.put("b", nested2687+"/uploads/"+inner2687+"/manifest.json.gz", 20, std, written)
			closesOfA := func() int {
				t.Helper()
				n := 0
				for _, e := range accrualEntryOf(t, outer2687) {
					n += len(e.Closes)
				}
				return n
			}

			var stderr bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true, verbose: true, stderr: &stderr})
			require.NoError(t, err, out)
			assert.Contains(t, stderr.String(), `warning: S3 denied listing "s3://b/`+nested2687+`"`)
			assert.Zero(t, closesOfA(), "A's entry isn't closed while S3 denies a location:\n%s", out)
			assert.Contains(t, out, `"s3://b/nest": 1 uploads`, "A isn't among the uploads listed there")
			assert.NotContains(t, out, `its upload is stored under "s3://b/nest"`, "A isn't held there")
			assert.NotContains(t, out, `where an upload stored inside its root is recorded, so which of the objects under its root`,
				"A isn't left unmeasured there")
			assert.Contains(t, out, "its upload may have been moved there; it stays open until a run that can list it checks there",
				"A's entry is held for the location S3 denied:\n%s", out)
			data, err := os.ReadFile(record)
			require.NoError(t, err)
			var doc struct {
				Listings []cost.ListingRecord `json:"listings"`
			}
			require.NoError(t, json.Unmarshal(data, &doc))
			for _, r := range doc.Listings {
				assert.False(t, slices.ContainsFunc(r.Uploads, func(u cost.ListingUpload) bool { return u.Upload == outer2687 }),
					"the listing record finds A at %s", r.Location)
			}

			f.deniedUnder = nil
			out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
			require.NoError(t, err, out)
			assert.Equal(t, 1, closesOfA(), "a run that lists B's location closes A's entry as gone:\n%s", out)
			assert.Contains(t, out, `gone          "`+outer2687+`"`)
		})
	}
}

// TestListReconcileLocation_ADeniedNestedUploadsObjectsKeepTheirIdentity
// pins that the objects #2760 keeps apart as a denied nested upload's carry
// their identity as listed (cost.ObjectIdentity), as every other object a
// listing keeps apart as a nested upload's does (#2729). A's root under
// s3://b/nest holds no data of A's own, only B's, whose location S3 denies
// the run, so nested names B's objects for A. Each was named "", which
// matches no object a listing record's measure of A counted
// (cost.ListedNested.Object), so a close that took them would book them
// deleted, with an early deletion of data still stored, which errs high.
// None does today: every close of A's entries is held while a location is
// unlisted (cost.ReconcileUnlisted). So this pins the listing, not a run.
func TestListReconcileLocation_ADeniedNestedUploadsObjectsKeepTheirIdentity(t *testing.T) {
	const ia, std = s3types.ObjectStorageClassStandardIa, s3types.ObjectStorageClassStandard
	at := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	chunk := nested2687 + "/uploads/" + inner2687 + "/shard-0/chunk-0.tar.zst"
	inner := nested2687 + "/uploads/" + inner2687 + "/manifest.json.gz"
	location := "s3://b/" + nested2687
	for _, tc := range []struct {
		name     string
		manifest bool // A's root holds its manifest
	}{
		{name: "nothing of A's own"},
		{name: "A's manifest only", manifest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1000}
			if tc.manifest {
				f.put("b", "nest/uploads/"+outer2687+"/manifest.json.gz", 10, std, at)
			}
			f.put("b", chunk, 200, ia, at.Add(time.Hour))
			f.put("b", inner, 20, std, at.Add(time.Hour))
			for i := range f.objects["b"] {
				o := &f.objects["b"][i]
				o.ETag = aws.String(`"` + aws.ToString(o.Key) + `"`)
			}
			unlisted := map[uploadAt]string{{prefix: manifest.NormalizePrefix(nested2687), id: inner2687}: location}

			uploads, nested, _, missing, err := listReconcileLocationCounting(context.Background(), f, "b", "nest", nil, unlisted, nil, nil, nil, nil)
			require.NoError(t, err)
			require.False(t, missing)
			assert.Empty(t, uploads[outer2687].Unmeasured, "A isn't left unmeasured there (#2753)")
			assert.ElementsMatch(t, []cost.ListedNested{
				{Upload: inner2687, Location: location, Class: "STANDARD_IA", Bytes: 200,
					Object: cost.ObjectIdentity(chunk, `"`+chunk+`"`, 200, at.Add(time.Hour))},
				{Upload: inner2687, Location: location, Class: "STANDARD", Bytes: 20,
					Object: cost.ObjectIdentity(inner, `"`+inner+`"`, 20, at.Add(time.Hour))},
			}, nested[outer2687], "B's objects, kept apart for A, as listed")
		})
	}
}
