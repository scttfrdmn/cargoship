//go:build integration

package cmd

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestScuttle_APlantedManifestLeavesTheUploadsEntryOpenOnWhatItCredits
// pins #2755 against the emulator. Upload V's manifest records p, and a
// chunk of V is under its rooted root /p/uploads/V/, as a v0.44.0-v0.51.1
// resume of an upload to s3://b//p stored one. Anyone who may list the root
// and store objects under p can store a manifest of another upload, A,
// there that names the chunk at the size the listing shows (#2713's
// residual). The scuttle of p deleted V's manifest and closed V's entries,
// which left the chunk billed with nothing naming it. The scuttle still
// doesn't delete the chunk, nor refuse, and doesn't judge by totals: it
// names the chunk as not deleted, and its record counts it on V's entries,
// which stay open on it. That errs high if the chunk is A's, never low. So
// it does with V's objects under p padded, which a comparison of totals
// took to stand for the chunk, and with an entry of V that counts more
// than is stored, which such a comparison refused over for good.
func TestScuttle_APlantedManifestLeavesTheUploadsEntryOpenOnWhatItCredits(t *testing.T) {
	for _, tc := range []struct {
		name string
		pad  bool // an object of V's under p, past what its entries count
		over bool // an entry of V, recorded with no location, that counts more than is stored
	}{
		{name: "a plant naming the chunk at its size"},
		{name: "and V's objects under p padded", pad: true},
		{name: "and an entry of V that counts more than is stored", over: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			deletionStore(t)
			ctx := context.Background()
			prefix := fmt.Sprintf("scuttle-kept-2755-%d", time.Now().UnixNano())
			src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10)})
			id := e.uploadedIDWith(t, src, prefix, "--project", "p")
			root := "/" + prefix + "/uploads/" + id + "/"
			chunk := root + "shard-0/chunk-9.tar.zst"
			vData := "V's data"
			put := func(k, body string) {
				t.Helper()
				_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
					Body: strings.NewReader(body)})
				require.NoError(t, err)
			}
			put(chunk, vData)
			if tc.pad {
				put(prefix+"/uploads/"+id+"/pad", strings.Repeat("p", 1<<20))
			}
			if tc.over {
				mgr, err := loadCostManager(ctx)
				require.NoError(t, err)
				require.NoError(t, mgr.RecordCompletedUploadByClass(ctx, id, []cost.ClassUsage{{StorageClass: cargoconfig.StorageClassStandard,
					SizeBytes: 1 << 30, StoredBytes: 1 << 30, Objects: 100}}, testRegion, id, "p", nil))
			}
			planted, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: e.bucket, Prefix: "/" + prefix,
				SourcePath: "/src", TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "uploads/A/shard-0/chunk-9.tar.zst",
					CompressedSize: int64(len(vData))}}}).ToJSON()
			require.NoError(t, err)
			put(root+manifest.ManifestFileName, string(planted))
			rooted := e.keys(t, strings.TrimSuffix(root, "/"))
			require.NotEmpty(t, openEntriesOf(t, id))
			location := "s3://" + e.bucket + "/" + prefix

			for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
				out, err := runOut(t, NewScuttleCmd(), append([]string{"--bucket", e.bucket, "--prefix", prefix, "--region", testRegion},
					args...)...)
				require.NoError(t, err, "%v: nothing is refused:\n%s", args, out)
				assert.Contains(t, out, "Not deleted", args)
				assert.Contains(t, out, strconv.Quote("s3://"+e.bucket+"/"+chunk), "%v: the chunk is named", args)
				assert.Contains(t, out, fmt.Sprintf("upload %q's budget entry stays open on them until they are gone", id), args)
				assert.NotContains(t, out, "delete-object", "%v: no command deletes an object there", args)
				assert.NotContains(t, out, "--prefix "+shellArg(root), "%v: nor the root", args)
				assert.ElementsMatch(t, rooted, e.keys(t, strings.TrimSuffix(root, "/")), "%v: nothing under the rooted root is deleted",
					args)
			}
			assert.Empty(t, e.keysUnder(t, prefix, id), "V's manifest is deleted, as the scuttle intends")
			assert.NotEmpty(t, openEntriesOf(t, id), "V's entries stay open")
			if tc.over {
				return // how the record cuts an entry that counts more than is stored is the budget store's
			}
			mgr, err := loadCostManager(ctx)
			require.NoError(t, err)
			assert.Equal(t, map[string]cost.ListedClass{string(cargoconfig.StorageClassStandard): {Bytes: int64(len(vData)), Objects: 1}},
				mgr.ReconcileOpenSizes(location)[id], "V's entry at p is open on the chunk alone")
		})
	}
}
