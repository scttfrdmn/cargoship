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

// TestScuttle_APlantedManifestDoesntClearWhatTheLedgerCounts pins #2755
// against the emulator, from #2713's residual. Upload V's manifest records
// p, and a chunk of V is under its rooted root /p/uploads/V/, as a
// v0.44.0-v0.51.1 resume of an upload to s3://b//p stored one, which V's
// entries count. One who may list the root and store objects under p
// stored a manifest of another upload, A, there that names the chunk at the
// size the listing shows: a scuttle of p took the chunk for A's, deleted
// V's manifest and closed V's entries, which left the chunk billed with
// nothing naming it. V's entries count more than is stored of it under p,
// which no one who may only store objects can change, so the scuttle
// refuses now, in a dry run too, names the chunk and deletes nothing.
func TestScuttle_APlantedManifestDoesntClearWhatTheLedgerCounts(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("scuttle-planted-2755-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10)})
	id := e.uploadedIDWith(t, src, prefix, "--project", "p")
	root := "/" + prefix + "/uploads/" + id + "/"
	chunk := root + "shard-0/chunk-9.tar.zst"
	vData := "V's data"
	put := func(k, body string) {
		t.Helper()
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k), Body: strings.NewReader(body)})
		require.NoError(t, err)
	}
	put(chunk, vData)
	// V's entries count the chunk too, as the run that stored it booked it.
	mgr, err := loadCostManager(ctx)
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(ctx, id, []cost.ClassUsage{{StorageClass: cargoconfig.StorageClassStandardIA,
		SizeBytes: int64(len(vData)), StoredBytes: int64(len(vData)), Objects: 1, Location: "s3://" + e.bucket + "/" + prefix}},
		testRegion, id, "p", nil))
	require.Len(t, openEntriesOf(t, id), 2)

	planted, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: e.bucket, Prefix: "/" + prefix,
		SourcePath: "/src", TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "uploads/A/shard-0/chunk-9.tar.zst",
			CompressedSize: int64(len(vData))}}}).ToJSON()
	require.NoError(t, err)
	put(root+manifest.ManifestFileName, string(planted))
	manifests := e.keysUnder(t, prefix, id)
	require.NotEmpty(t, manifests)
	rooted := e.keys(t, strings.TrimSuffix(root, "/"))

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewScuttleCmd(), append([]string{"--bucket", e.bucket, "--prefix", prefix, "--region", testRegion},
			args...)...)
		require.Error(t, err, "%v: the scuttle took V's chunk for another upload's:\n%s", args, out)
		assert.Contains(t, err.Error(), fmt.Sprintf("doesn't show them that upload's: upload %q's open entries count", id), args)
		assert.Contains(t, err.Error(), "("+strconv.Quote("s3://"+e.bucket+"/"+chunk)+", which another upload's manifest there "+
			"names, at the size the listing shows, but which upload "+strconv.Quote(id)+"'s entries may count)", args)
		assert.Contains(t, err.Error(), "Nothing was deleted", args)
		assert.NotContains(t, err.Error(), "delete-object", "%v: no command deletes an object there", args)
		assert.Equal(t, manifests, e.keysUnder(t, prefix, id), "%v: V's manifest is kept", args)
		assert.ElementsMatch(t, rooted, e.keys(t, strings.TrimSuffix(root, "/")), "%v: and what is under the rooted root", args)
		assert.Len(t, openEntriesOf(t, id), 2, "%v: V's entries stay open", args)
	}
}
