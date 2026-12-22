//go:build integration

package cmd

import (
	"context"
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
// names the chunk and deletes nothing.
func TestScuttle_APlantedManifestClearsOnlyWhatItNames(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("scuttle-planted-2713-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10)})
	id := e.uploadedIDWith(t, src, prefix, "--project", "p")
	root := "/" + prefix + "/uploads/" + id + "/"
	chunk := root + "shard-0/chunk-9.tar.zst"
	planted, err := (&manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: e.bucket, Prefix: "/" + prefix,
		SourcePath: "/src"}).ToJSON()
	require.NoError(t, err)
	for k, body := range map[string]string{chunk: "V's data", root + manifest.ManifestFileName: string(planted)} {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k), Body: strings.NewReader(body)})
		require.NoError(t, err)
	}
	manifests := e.keysUnder(t, prefix, id)
	require.NotEmpty(t, manifests)
	rooted := e.keys(t, strings.TrimSuffix(root, "/"))

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewScuttleCmd(), append([]string{"--bucket", e.bucket, "--prefix", prefix, "--region", testRegion},
			args...)...)
		require.Error(t, err, "%v: the scuttle took V's chunk for another upload's:\n%s", args, out)
		assert.Contains(t, err.Error(), fmt.Sprintf("upload %s, whose manifest records the prefix %q and names nothing under "+
			"its rooted roots, but objects there shaped as an upload's own aren't named by the manifest of another upload "+
			"stored there (s3://%s/%s%s, of upload A)", id, prefix, e.bucket, root, manifest.ManifestFileName), args)
		assert.Contains(t, err.Error(), "(s3://"+e.bucket+"/"+chunk+")", "%v: it names the chunk", args)
		assert.Contains(t, err.Error(), "Nothing was deleted", args)
		assert.Equal(t, manifests, e.keysUnder(t, prefix, id), "%v: V's manifest is kept", args)
		assert.ElementsMatch(t, rooted, e.keys(t, strings.TrimSuffix(root, "/")), "%v: and what is under the rooted root", args)
		assert.Len(t, openEntriesOf(t, id), 1, "%v: V's entry stays open", args)
	}
}
