//go:build integration

package cmd

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_MarksEveryChunkItStoresAsReadByKey pins #1940's chunk mark.
// From v0.52.0 a balance reads each file it moves from the chunk its entry's
// key names (#1938), and records where its bytes came from, so its chunks
// don't hold another version's bytes, as an older balance's of a compacted
// version could (#1930). The manifest records that per file
// (rebalanced_from), but a compaction by an older release drops it, and
// leaves the moved files looking unchecked. So a chunk the balance stores of
// files that each record their origin, as every file of an upload no older
// balance moved does, carries the user metadata cargoship-rebalance: by-key,
// on the chunk object, which no compaction rewrites. It is sent with the
// chunk's PutObject, so it needs no permission beyond s3:PutObject: no
// request but the PutObject writes to a new chunk, and with --tag-chunks off
// none sends a tag. S3 keeps user metadata on a single CopyObject in place,
// such as a change of storage class under the default COPY directive, so a
// re-classed chunk keeps it. #1995 review, F4: the upload's own chunks carry
// none.
func TestBalance_MarksEveryChunkItStoresAsReadByKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		tag  bool
	}{
		{name: "without --tag-chunks"},
		{name: "with --tag-chunks", tag: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			balanceSettings(t)
			balanceTagChunks = tc.tag
			prefix, id := balanceUpload(t, e, "chunk-mark-1940", 300, 16*1024, 8, "STANDARD")
			ctx := context.Background()

			var mu sync.Mutex
			puts := map[string]http.Header{}
			var others []string
			rec := &hookTransport{before: func(r *http.Request) {
				if !strings.Contains(r.URL.Path, "/chunk-rebalance-") || r.Method == http.MethodGet || r.Method == http.MethodHead {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if r.Method == http.MethodPut && r.URL.Query().Get("x-id") == "PutObject" {
					puts[r.URL.Path] = r.Header.Clone()
					return
				}
				others = append(others, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
			}}
			out, err := e.balanceVia(prefix, id, rec)
			require.NoError(t, err, out)
			require.Contains(t, out, "Files moved:")

			m := e.manifestOf(t, prefix, id)
			var stored []string
			for _, c := range m.Chunks {
				if manifest.IsRebalanceChunkKey(m.Prefix, m.Bucket, c.S3Key) {
					stored = append(stored, manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key))
				}
			}
			require.NotEmpty(t, stored, "the balance stored new chunks")
			assert.Len(t, puts, len(stored), "one PutObject of each new chunk")
			assert.Empty(t, others, "no request but its PutObject writes to a new chunk")
			for path, h := range puts {
				assert.Equal(t, manifest.RebalanceChunkByKey, h.Get("X-Amz-Meta-"+manifest.RebalanceChunkMetaKey), path)
				if !tc.tag {
					assert.Empty(t, h.Get("X-Amz-Tagging"), "%s: no tag without --tag-chunks", path)
				}
			}
			for _, key := range stored {
				head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				require.NoError(t, err)
				assert.Equal(t, manifest.RebalanceChunkByKey, head.Metadata[manifest.RebalanceChunkMetaKey], key)
			}
			own := 0
			for _, c := range m.Chunks {
				if manifest.IsRebalanceChunkKey(m.Prefix, m.Bucket, c.S3Key) {
					continue
				}
				own++
				key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)
				head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				require.NoError(t, err)
				_, marked := head.Metadata[manifest.RebalanceChunkMetaKey]
				assert.False(t, marked, "%s, the upload's own chunk, carries no mark", key)
			}
			require.Positive(t, own, "the upload's own chunks are checked too")

			// A copy in place that changes the storage class, as `aws s3 cp`
			// with --storage-class does, keeps the mark.
			key := stored[0]
			_, err = e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
				CopySource: aws.String(e.bucket + "/" + key), StorageClass: types.StorageClassStandardIa})
			require.NoError(t, err)
			head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			require.NoError(t, err)
			assert.Equal(t, types.StorageClassStandardIa, head.StorageClass, "the copy re-classed the chunk")
			assert.Equal(t, manifest.RebalanceChunkByKey, head.Metadata[manifest.RebalanceChunkMetaKey], "a re-classed chunk keeps the mark")
		})
	}
}
