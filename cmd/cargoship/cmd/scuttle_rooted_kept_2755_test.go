package cmd

import (
	"bytes"
	"context"
	"maps"
	"strconv"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseRootedSweep_KeepsARootAnotherUploadsManifestClears pins #2755.
// Upload V's manifest records p, and a chunk of V is under its rooted root
// /p/uploads/V/. A manifest of another upload, A, stored there names it at
// the size the listing shows, which anyone who may list the root and store
// objects under p can store. The sweep doesn't refuse, and gives the root
// back, the chunk credited to A at its listed size, so that the scuttle
// names it as not deleted and its record counts it on V's entries
// (heldRootedOf). A root such a manifest doesn't clear is refused as
// before, and gives nothing back.
func TestRefuseRootedSweep_KeepsARootAnotherUploadsManifestClears(t *testing.T) {
	const (
		root  = "/p/uploads/V/"
		chunk = root + "shard-0/chunk-9.tar.zst"
	)
	for _, tc := range []struct {
		name string
		size int64 // what A's manifest records of the chunk
		kept bool
	}{
		{name: "naming the chunk at its listed size", size: 8, kept: true},
		{name: "naming it at another size", size: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1000, bodies: map[string]map[string][]byte{"b": {}}}
			putBody := func(key string, data []byte) {
				f.bodies["b"][key] = data
				f.put("b", key, int64(len(data)), s3types.ObjectStorageClassStandard, time.Now().Add(-time.Hour))
			}
			at := time.Now().Add(-time.Hour)
			f.put("b", "p/uploads/V/shard-0/chunk-0.tar.zst", 1, s3types.ObjectStorageClassStandard, at)
			f.put("b", chunk, 8, s3types.ObjectStorageClassStandard, at)
			mv, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "p", SourcePath: "/src",
				TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "p/uploads/V/shard-0/chunk-0.tar.zst", CompressedSize: 1}}}).ToJSON()
			require.NoError(t, err)
			ma, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: "b", Prefix: "/p", SourcePath: "/src",
				TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "uploads/A/shard-0/chunk-9.tar.zst", CompressedSize: tc.size}}}).ToJSON()
			require.NoError(t, err)
			putBody("p/uploads/V/manifest.json", mv)
			putBody(root+manifest.ManifestFileName, ma)
			before := map[string]bool{"p/uploads/V/manifest.json": true, "p/uploads/V/shard-0/chunk-0.tar.zst": true}

			kept, err := refuseRootedSweep(context.Background(), f, fakeSweepManifests(f), "b", "p/", maps.Keys(before))
			if !tc.kept {
				require.Error(t, err)
				assert.Nil(t, kept)
				return
			}
			require.NoError(t, err)
			require.Len(t, kept, 1)
			assert.Equal(t, uploadAt{prefix: "p", id: "V"}, kept[0].upload)
			assert.Equal(t, root, kept[0].root)
			assert.Equal(t, map[string]int64{chunk: 8}, kept[0].objects, "the chunk, credited at its listed size, and not A's manifest")
			assert.Equal(t, map[uploadAt]heldRooted{{prefix: "p", id: "V"}: {roots: []string{root}, files: map[string]bool{chunk: true}}},
				heldRootedOf(kept), "what the record counts as V's")

			var out bytes.Buffer
			printKeptRooted(&out, "b", kept, true)
			for _, s := range []string{
				"Not deleted, outside the prefix",
				`upload "V" ("s3://b/p"): 1 object (8 B) under "s3://b//p/uploads/V/", which "s3://b//p/uploads/V/manifest.json", ` +
					`of upload "A" names:`,
				strconv.Quote("s3://b/" + chunk),
				`Not deleted, so upload "V"'s budget entry stays open on them until they are gone.`,
			} {
				assert.Contains(t, out.String(), s)
			}
			assert.NotContains(t, out.String(), "cargoship ", "no command deletes anything there")
			out.Reset()
			printKeptRooted(&out, "b", kept, false)
			assert.NotContains(t, out.String(), "budget entry", "with no budget store, no entry is named")
			assert.Equal(t, "1 object (8 B) of 1 upload, in rooted roots another upload's manifest names them in (see above)",
				leftStoredLine(nil, kept...))
		})
	}
}
