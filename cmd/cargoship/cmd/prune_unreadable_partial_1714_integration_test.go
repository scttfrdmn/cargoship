//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_AnUnreadablePartialHasAWayOut pins #1714's review. An interrupted
// upload whose partial manifest can't be read stops a prune, since it could
// build on a version the prune removes, but the refusal named no way out, and
// `cargoship delete` of that upload failed on the same partial manifest. So a
// corrupt partial manifest, or one under a KMS key the pruner can't use,
// blocked every prune under the prefix. The refusal now names the delete
// that removes it: --allow-unreadable, or --allow-relocated for a partial
// manifest that records another upload ID. That delete works, and the prune
// then goes ahead.
func TestPrune_AnUnreadablePartialHasAWayOut(t *testing.T) {
	for _, tc := range []struct {
		name string
		flag string
		// spoil leaves an interrupted upload under prefix whose partial
		// manifest prune can't use, given interrupted, a readable one, and
		// returns its ID.
		spoil func(t *testing.T, e *uploadEmulator, prefix, interrupted string) string
	}{
		{name: "corrupt", flag: "--allow-unreadable",
			spoil: func(t *testing.T, e *uploadEmulator, prefix, interrupted string) string {
				e.putObject(t, prefix+"/uploads/"+interrupted+"/"+manifest.PartialManifestFileNameGZ, "cargoship-test 1714 not a manifest")
				return interrupted
			}},
		{name: "records another upload ID", flag: "--allow-relocated",
			spoil: func(t *testing.T, e *uploadEmulator, prefix, interrupted string) string {
				const copied = "20261206-1714000000000002"
				out, err := e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(prefix + "/uploads/" + interrupted + "/" + manifest.PartialManifestFileNameGZ)})
				require.NoError(t, err)
				body, err := io.ReadAll(out.Body)
				require.NoError(t, err)
				require.NoError(t, out.Body.Close())
				_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(prefix + "/uploads/" + copied + "/" + manifest.PartialManifestFileNameGZ), Body: bytes.NewReader(body)})
				require.NoError(t, err)
				e.putObject(t, prefix+"/uploads/"+copied+"/shard-0/chunk-copied.tar.zst", "cargoship-test 1714 copied chunk")
				return copied
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			const prefix = "prune-unreadable-1714"
			m, _ := e.uploadChunked(t, prefix)
			interrupted := m.UploadID
			e.interruptUpload(t, prefix, interrupted)

			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1714 a\n", "b.txt": "cargoship-test 1714 b\n"})
			out, err := e.upload(t, src, prefix, "--direct-upload=false")
			require.NoError(t, err, out)
			v1 := e.newUploadID(t, prefix, interrupted)
			first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
			require.NoError(t, err)
			touchFile(t, src, "a.txt", "cargoship-test 1714 a, v2\n", time.Now().Add(-time.Hour))
			out, err = e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
			require.NoError(t, err, out)

			bad := tc.spoil(t, e, prefix, interrupted)
			badURL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + bad
			staleListing(t, nil) // the interrupted uploads stopped long ago
			base := "s3://" + e.bucket + "/" + prefix
			prune := []string{"prune", base, "--dataset-id", first.DatasetID, "--keep-last", "1", "--region", testRegion, "--force"}

			before := e.keys(t, prefix)
			out, err = runOut(t, NewDatasetCmd(), prune...)
			require.Error(t, err, "a partial manifest prune can't read stops it:\n%s", out)
			t.Log(err)
			assert.ErrorContains(t, err, "cargoship delete "+badURL+" "+tc.flag, "the refusal names the way out")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "a refused prune changes nothing")

			out, err = runOut(t, NewDeleteCmd(), badURL, "--region", testRegion, "--yes")
			require.Error(t, err, "without the flag, delete refuses the partial manifest:\n%s", out)
			t.Log(err)
			assert.ErrorContains(t, err, tc.flag, "and names the flag")

			out, err = runOut(t, NewDeleteCmd(), badURL, "--region", testRegion, "--yes", tc.flag)
			require.NoError(t, err, "the way out the refusal names works:\n%s", out)
			for _, k := range e.keys(t, prefix) {
				assert.False(t, strings.HasPrefix(k, prefix+"/uploads/"+bad+"/"), "delete left %s:\n%s", k, out)
			}

			out, err = runOut(t, NewDatasetCmd(), prune...)
			require.NoError(t, err, "then the prune goes ahead:\n%s", out)
			_, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
			assert.True(t, manifest.IsNotFound(err), "v1 is pruned: %v", err)
		})
	}
}
