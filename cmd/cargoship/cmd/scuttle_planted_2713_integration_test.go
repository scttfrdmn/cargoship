//go:build integration

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestScuttle_APlantedManifestClearsOnlyWhatItNames pins #2713 against the
// emulator. Upload V's manifest records p, and a chunk of V is under its
// rooted root /p/uploads/V/, as a v0.44.0-v0.51.1 resume of an upload to
// s3://b//p stored one. A manifest of another upload, A, that records "/p",
// stored there by anyone who may store objects under the prefix, cleared the
// root: a scuttle of p took the chunk for A's, closed V's entry and deleted
// V's manifest, so the chunk stayed billed with nothing naming it. Such a
// manifest clears only the objects it names now, and the scuttle refuses,
// names the chunk and deletes nothing. The review: and one that names the
// chunk by the name upload A gives it, which an upload's names make
// predictable, read as a copy there is, re-keyed to V, did the same. It
// clears an object only at the size the listing shows and a checksum its
// bytes match.
func TestScuttle_APlantedManifestClearsOnlyWhatItNames(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("scuttle-planted-2713-%d", time.Now().UnixNano())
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
	// byName is the chunk as upload A's manifest names it, by the name A
	// gives its first chunk of shard 0 numbered 9.
	byName := func(c manifest.ChunkEntry) []manifest.ChunkEntry {
		c.S3Key = "uploads/A/shard-0/chunk-9.tar.zst"
		return []manifest.ChunkEntry{c}
	}
	otherSum := sha256.Sum256([]byte("cargoship-test 2713 other bytes"))
	// #2713 review: the way forward deletes only what the manifest doesn't
	// show A's, by its key, and never the root, which holds A's manifest.
	strayDelete := "aws s3api delete-object --bucket " + shellArg(e.bucket) + " --key " + shellArg(chunk)
	for _, plant := range []struct {
		name   string
		chunks []manifest.ChunkEntry
		way    string // what the refusal names to do of the chunk
	}{
		{name: "naming nothing", way: strayDelete},
		{name: "naming V's chunk by its name, at its size", chunks: byName(manifest.ChunkEntry{CompressedSize: int64(len(vData))}),
			way: "Tell whose s3://" + e.bucket + "/" + chunk + " is before you delete any"},
		{name: "naming V's chunk by its name, at its size and another checksum",
			chunks: byName(manifest.ChunkEntry{CompressedSize: int64(len(vData)), Checksum: hex.EncodeToString(otherSum[:])}),
			way:    strayDelete},
	} {
		planted, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: e.bucket, Prefix: "/" + prefix,
			SourcePath: "/src", ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256, TotalChunks: len(plant.chunks),
			Chunks: plant.chunks}).ToJSON()
		require.NoError(t, err)
		put(root+manifest.ManifestFileName, string(planted))
		manifests := e.keysUnder(t, prefix, id)
		require.NotEmpty(t, manifests)
		rooted := e.keys(t, strings.TrimSuffix(root, "/"))

		for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
			out, err := runOut(t, NewScuttleCmd(), append([]string{"--bucket", e.bucket, "--prefix", prefix, "--region", testRegion},
				args...)...)
			require.Error(t, err, "%s %v: the scuttle took V's chunk for another upload's:\n%s", plant.name, args, out)
			assert.Contains(t, err.Error(), fmt.Sprintf("upload %s, whose manifest records the prefix %q and names nothing under "+
				"its rooted roots, but objects there shaped as an upload's own aren't named by the manifest of another upload "+
				"stored there (s3://%s/%s%s, of upload A)", id, prefix, e.bucket, root, manifest.ManifestFileName), "%s %v", plant.name, args)
			assert.Contains(t, err.Error(), "(s3://"+e.bucket+"/"+chunk+")", "%s %v: it names the chunk", plant.name, args)
			assert.Contains(t, err.Error(), "Nothing was deleted", "%s %v", plant.name, args)
			assert.Contains(t, err.Error(), plant.way, "%s %v", plant.name, args)
			assert.Contains(t, err.Error(), "Don't scuttle or delete anything else there: s3://"+e.bucket+"/"+root+
				manifest.ManifestFileName+", of upload A", "%s %v", plant.name, args)
			assert.NotContains(t, err.Error(), "--prefix "+shellArg(root), "%s %v: the root isn't named to scuttle", plant.name, args)
			if plant.way != strayDelete {
				assert.NotContains(t, err.Error(), "delete-object", "%s %v: nothing shows whose the chunk is", plant.name, args)
			}
			assert.Equal(t, manifests, e.keysUnder(t, prefix, id), "%s %v: V's manifest is kept", plant.name, args)
			assert.ElementsMatch(t, rooted, e.keys(t, strings.TrimSuffix(root, "/")), "%s %v: and what is under the rooted root",
				plant.name, args)
			assert.Len(t, openEntriesOf(t, id), 1, "%s %v: V's entry stays open", plant.name, args)
		}
	}
}
