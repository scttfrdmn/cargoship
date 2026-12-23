package cmd

import (
	"context"
	"fmt"
	"maps"
	"os"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseRootedSweep_AManifestThatCopiesTheListingDoesntClearWhatTheLedgerCounts
// pins #2755. Upload V's manifest records p, and names its chunk-0 there; a
// chunk of V is under its rooted root /p/uploads/V/, as a v0.44.0-v0.51.1
// resume of an upload to s3://b//p stored one, and V's entry counts both.
// Another upload A's manifest there that names the chunk at the size the
// listing shows clears the root (#2713 review round 4): anyone who may list
// the root and store objects under the prefix can store one, and a scuttle
// of p then deleted V's manifest and closed its entry, which left the chunk
// billed with nothing naming it. The root is held now while V's open
// entries count more of it than is stored under p, which no one who may
// only store objects can change, and nothing is deleted. Where they count
// no more, or there is no budget store, the residual stands: the root is
// cleared, as before.
func TestRefuseRootedSweep_AManifestThatCopiesTheListingDoesntClearWhatTheLedgerCounts(t *testing.T) {
	const (
		own     = "p/uploads/V/shard-0/chunk-0.tar.zst"
		chunk   = "/p/uploads/V/shard-0/chunk-9.tar.zst"
		planted = "/p/uploads/V/manifest.json"
	)
	vBytes := []byte("cargoship-test 2755 V's chunk")
	n := int64(len(vBytes))
	ofV, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "p", SourcePath: "/src",
		TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "uploads/V/shard-0/chunk-0.tar.zst", CompressedSize: 1}}}).ToJSON()
	require.NoError(t, err)
	// ofA names V's chunk by the name A gives its chunk-9, at the size the
	// listing shows.
	ofA, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: "b", Prefix: "/p", SourcePath: "/src",
		TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "uploads/A/shard-0/chunk-9.tar.zst", CompressedSize: n}}}).ToJSON()
	require.NoError(t, err)
	record := func(t *testing.T, stored, raw, objects int64) {
		t.Helper()
		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
			StorageClass: cargoconfig.StorageClassStandard, SizeBytes: raw, StoredBytes: stored, Objects: objects,
			Location: "s3://b/p"}}, "us-east-1", "V", "p", nil))
	}
	const held = `upload "V", whose manifest records the prefix "p" and names nothing under its rooted roots, but the manifest of ` +
		`another upload stored there ("s3://b//p/uploads/V/manifest.json", of upload "A"), which names each object there at the ` +
		`size the listing shows, doesn't show them that upload's`
	named := fmt.Sprintf(`(%q, which another upload's manifest there names, at the size the listing shows, but which upload "V"'s `+
		`entries may count)`, "s3://b/"+chunk)
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, f *fakeBuckets)
		denied string   // a prefix S3 denies listing, once the sweep's own listing is made
		want   []string // the refusal says each; nil is no refusal
	}{
		{name: "V's entry counts the chunk there too", setup: func(t *testing.T, _ *fakeBuckets) {
			reconcileStore(t)
			record(t, 1+n, 1+n, 2)
		}, want: []string{held + fmt.Sprintf(`: upload "V"'s open entries count %d B in 2 objects, more than is stored of it under `+
			`the prefix "p", 1 B in 1 objects, so they may be its own`, 1+n), named, "Nothing was deleted", checkV("manifest.json")}},
		{name: "V's entry counts as many objects, and the chunk's bytes", setup: func(t *testing.T, _ *fakeBuckets) {
			reconcileStore(t)
			record(t, 1+n, 1+n, 1)
		}, want: []string{held + fmt.Sprintf(`: upload "V"'s open entries count %d B in 1 objects, more than is stored of it under `+
			`the prefix "p", 1 B in 1 objects`, 1+n), named}},
		{name: "the listing of V's root under p fails", setup: func(t *testing.T, _ *fakeBuckets) {
			reconcileStore(t)
			record(t, 1, 1, 1)
		}, denied: "b/p/uploads/V/", want: []string{held + ` while the listing of "s3://b/p/uploads/V/", which tells what of upload ` +
			`"V" is stored under the prefix, fails`, named}},
		{name: "the budget store can't be read", setup: func(t *testing.T, _ *fakeBuckets) {
			store, _ := windowStore(t)
			require.NoError(t, os.WriteFile(store, []byte("{"), 0o600))
		}, want: []string{held + ` while the budget store, which records what upload "V"'s entries count, can't be read`, named}},
		// The residual stands where the ledger shows the chunk isn't V's,
		// or nothing records what is V's.
		{name: "V's entry counts what is under p alone", setup: func(t *testing.T, _ *fakeBuckets) {
			reconcileStore(t)
			record(t, 1, 1, 1)
		}},
		{name: "V's entry counts its raw size, in as many objects", setup: func(t *testing.T, _ *fakeBuckets) {
			reconcileStore(t)
			record(t, 0, 1+n, 1)
		}},
		{name: "no budget store", setup: func(*testing.T, *fakeBuckets) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 100, deniedPrefixes: map[string]bool{}, bodies: map[string]map[string][]byte{"b": {
				"p/uploads/V/manifest.json": ofV, chunk: vBytes, planted: ofA}}}
			for _, k := range []string{"p/uploads/V/manifest.json", own, chunk, planted} {
				size := int64(1)
				if body, ok := f.bodies["b"][k]; ok {
					size = int64(len(body))
				}
				f.put("b", k, size, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			tc.setup(t, f)
			ctx := context.Background()
			before, err := listObjectsUnder(ctx, f, "b", []string{"p/"})
			require.NoError(t, err)
			if tc.denied != "" {
				f.deniedPrefixes[tc.denied] = true
			}
			err = refuseRootedSweep(ctx, f, fakeSweepManifests(f), "b", "p/", maps.Keys(before))
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, s := range tc.want {
				assert.Contains(t, err.Error(), s)
			}
			for _, s := range []string{"delete-object", "--prefix /p/uploads/V/"} {
				assert.NotContains(t, err.Error(), s, "no command deletes anything there")
			}
		})
	}
}
