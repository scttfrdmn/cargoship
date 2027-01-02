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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_StoresEachChunkWithOnePutObjectAndNoMark pins #3169. From
// v0.52.0 a balance stored each chunk it built, of files that each record
// their origin, with the user metadata cargoship-rebalance: by-key (#1940),
// for the check of the files a balance before v0.52.0 moved to read. That
// check is gone: under the format floor (#3166) no manifest this release
// reads holds such a file. So nothing reads the mark, and a balance stores
// none. Each chunk it writes is still one PutObject, the only request that
// writes to it, with no tag without --tag-chunks (#1077).
func TestBalance_StoresEachChunkWithOnePutObjectAndNoMark(t *testing.T) {
	const mark = "cargoship-rebalance"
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
			prefix, id := balanceUpload(t, e, "chunk-put-3169", 300, 16*1024, 8, "STANDARD")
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
				assert.Empty(t, h.Get("X-Amz-Meta-"+mark), "%s: no mark", path)
				if !tc.tag {
					assert.Empty(t, h.Get("X-Amz-Tagging"), "%s: no tag without --tag-chunks", path)
				}
			}
			for _, c := range m.Chunks {
				key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)
				head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				require.NoError(t, err)
				_, marked := head.Metadata[mark]
				assert.False(t, marked, "%s carries no mark", key)
			}
		})
	}
}
