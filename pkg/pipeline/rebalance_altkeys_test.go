package pipeline

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// deniedS3 returns an S3 client for bucket "b" that holds objects (key →
// body) and answers a GET or HEAD of any other key 403 AccessDenied, as S3
// answers a missing key to a caller without s3:ListBucket. asked gets each
// key requested, in order.
func deniedS3(t *testing.T, objects map[string]string, asked *[]string) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/b/")
		*asked = append(*asked, key)
		body, ok := objects[key]
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
			}
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, body)
		}
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true, RetryMaxAttempts: 1,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	})
}

// rootLister answers ListObjectsV2 from keys, or with err.
type rootLister struct {
	keys []string
	err  error
}

func (l rootLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if l.err != nil {
		return nil, l.err
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range l.keys {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
		}
	}
	return out, nil
}

// TestObsoleteAt: a vacated source chunk read at another of its keys is
// deleted there when that is its pre-#1012 twin, or its prior key in no
// stored upload's root (#1637). In the root of a stored upload, such as the
// same upload copied to the bucket root, or one that can't be listed, it
// stays.
func TestObsoleteAt(t *testing.T) {
	ctx := context.Background()
	copied := manifest.NewStoredUploads(rootLister{keys: []string{"uploads/u/" + manifest.ManifestFileNameGZ, "uploads/u/shard-0/chunk-0.tar"}}, "b")
	vacant := manifest.NewStoredUploads(rootLister{keys: []string{"uploads/u/shard-0/chunk-0.tar"}}, "b")
	unlisted := manifest.NewStoredUploads(rootLister{err: errors.New("AccessDenied")}, "b")
	assert.True(t, obsoleteAt(ctx, copied, "uploads//uploads/u/shard-0/chunk-0.tar", true), "the pre-#1012 twin")
	assert.True(t, obsoleteAt(ctx, vacant, "uploads/u/shard-0/chunk-0.tar", false), "a prior key no upload is stored at")
	assert.False(t, obsoleteAt(ctx, copied, "uploads/u/shard-0/chunk-0.tar", false), "the bucket root's copy")
	assert.False(t, obsoleteAt(ctx, unlisted, "uploads/u/shard-0/chunk-0.tar", false), "a root that can't be listed")
}

// TestChunkObject_AlternatesPastAccessDenied: balance reads a source chunk at
// its other keys when its key is NotFound or, for a caller without
// s3:ListBucket, AccessDenied (#1637): a chunk an earlier balance stored at
// its prior key was found by v0.51 for that caller, and must still be.
func TestChunkObject_AlternatesPastAccessDenied(t *testing.T) {
	const key, slashed, prior = "uploads/uploads/u/shard-0/chunk-rebalance-1.tar", "uploads//uploads/u/shard-0/chunk-rebalance-1.tar",
		"uploads/u/shard-0/chunk-rebalance-1.tar"
	alts := []string{slashed, prior}

	var asked []string
	c := deniedS3(t, map[string]string{prior: "chunk"}, &asked)
	head, found, err := headChunkObject(context.Background(), c, "b", key, alts)
	require.NoError(t, err)
	assert.Equal(t, prior, found)
	assert.EqualValues(t, 5, aws.ToInt64(head.ContentLength))
	assert.Equal(t, []string{key, slashed, prior}, asked)

	asked = nil
	out, found, err := getChunkObject(context.Background(), c, "b", key, alts)
	require.NoError(t, err)
	defer func() { _ = out.Body.Close() }()
	assert.Equal(t, prior, found)
	body, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	assert.Equal(t, "chunk", string(body))
	assert.Equal(t, []string{key, slashed, prior}, asked)

	// At no key: the error is the 403 the chunk's key got.
	asked = nil
	_, _, err = headChunkObject(context.Background(), deniedS3(t, nil, &asked), "b", key, alts)
	require.Error(t, err)
	assert.Equal(t, []string{key, slashed, prior}, asked)
	assert.True(t, strings.HasPrefix(err.Error(), key+": "), "the error names the key: %v", err)
	assert.Contains(t, err.Error(), "StatusCode: 403")
	assert.NotContains(t, err.Error(), "not at", "the 403 is the key's, as it is")
}
