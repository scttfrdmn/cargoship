//go:build integration

package cmd

import (
	"bytes"
	"context"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDelete_ARunStoringAChunkDuringTheDependentsRecheckIsRefused pins
// #2047's order for an upload with no final manifest: an interrupted one, or
// one that saved no manifest. What races its delete is a resume of it, and
// no version builds on it, so its own re-checks run after the dependents'. A
// resume that starts storing a chunk under it while delete re-lists the
// manifests under the prefix is seen, and the delete refused. Re-checked
// first, as an upload with a final manifest is, the upload looked idle, and
// its objects were deleted under the resume.
func TestDelete_ARunStoringAChunkDuringTheDependentsRecheckIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape func(e *uploadEmulator, t *testing.T, prefix, id string)
	}{
		{"an interrupted upload", func(e *uploadEmulator, t *testing.T, prefix, id string) { e.interruptUpload(t, prefix, id) }},
		{"an upload with no manifest", func(e *uploadEmulator, t *testing.T, prefix, id string) { e.orphanUpload(t, prefix, id) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "resume2047"
			m, url := e.uploadChunked(t, prefix)
			tc.shape(e, t, prefix, m.UploadID)
			before := e.keysUnder(t, prefix, m.UploadID)
			require.NotEmpty(t, before)
			key := prefix + "/uploads/" + m.UploadID + "/shard-3/chunk-in-flight.tar.zst"

			var mu sync.Mutex
			guardLists, started := 0, false
			var startErr error
			staleListing(t, func(listPrefix string) {
				mu.Lock()
				defer mu.Unlock()
				if listPrefix != manifest.UploadsPrefix(prefix) {
					return
				}
				// The second listing of every manifest is the re-check before deleting.
				if guardLists++; guardLists != 2 {
					return
				}
				started = true
				ctx := context.Background()
				mpu, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				if err == nil {
					_, err = e.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(e.bucket), Key: aws.String(key), UploadId: mpu.UploadId,
						PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("cargoship-test 2047 part"))})
				}
				startErr = err
			})

			out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			mu.Lock()
			defer mu.Unlock()
			require.True(t, started, "delete never re-listed the manifests before deleting:\n%s", out)
			require.NoError(t, startErr)
			require.Error(t, err, "a run is storing a chunk under the upload:\n%s", out)
			assert.Contains(t, err.Error(), "received a part")
			assert.Contains(t, err.Error(), "found re-checking just before the delete")
			assert.Equal(t, before, e.keysUnder(t, prefix, m.UploadID), "nothing is deleted")
			assert.Equal(t, []string{key}, e.openMultipartKeys(t, prefix), "a multipart upload receiving parts is not aborted")
		})
	}
}
