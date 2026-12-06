package manifest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// s3Answers is an S3 endpoint that answers a request for each key in it
// with that status and S3 error code (a HEAD gets the status alone, as from
// S3), and any other key 404 NoSuchKey.
type s3Answers map[string]s3Answer

type s3Answer struct {
	status int
	code   string
}

func (a s3Answers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ans, ok := a[strings.TrimPrefix(r.URL.Path, "/b/")] // path-style, bucket "b"
	if !ok {
		ans = s3Answer{http.StatusNotFound, "NoSuchKey"}
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(ans.status)
	if r.Method == http.MethodHead {
		return
	}
	body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + ans.code + `</Code><Message>cargoship-test</Message>`
	if ans.code == "InvalidObjectState" {
		body += `<StorageClass>GLACIER</StorageClass>`
	}
	_, _ = w.Write([]byte(body + `</Error>`))
}

// answersClient is a real S3 client for an s3Answers endpoint, so errors
// carry the SDK's response wrappers, the 403 status among them.
func answersClient(t *testing.T, a s3Answers) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials:      credentials.NewStaticCredentialsProvider("test", "test", ""),
		RetryMaxAttempts: 1,
	})
}

// TestIsAccessDenied_AnArchivedObjectIsNot: S3 answers a GET of an archived,
// unrestored object 403 InvalidObjectState, and isAccessDenied counted every
// 403 as a refusal, so a read passed an archived alternate over as "not
// there for this caller" (review round 2 of #1691). A chunk that misses at
// its key and is archived at its prior key was reported missing instead of
// archived, and a denial at its key lost the archived alternate as context.
// Only the AccessDenied and Forbidden codes are a denial now, and a bare 403
// only when the error carries no code.
func TestIsAccessDenied_AnArchivedObjectIsNot(t *testing.T) {
	ctx := context.Background()
	c := answersClient(t, s3Answers{
		"archived": {http.StatusForbidden, "InvalidObjectState"},
		"denied":   {http.StatusForbidden, "AccessDenied"},
	})
	get := func(key string) (struct{}, error) {
		_, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)})
		return struct{}{}, err
	}

	_, archived := get("archived")
	require.Error(t, archived)
	var state *types.InvalidObjectState
	require.ErrorAs(t, archived, &state, "the SDK's error for an archived object")
	assert.False(t, isAccessDenied(archived), "an archived object is not a refusal: %v", archived)
	_, denied := get("denied")
	assert.True(t, isAccessDenied(denied), "%v", denied)
	_, missing := get("missing")
	assert.False(t, isAccessDenied(missing), "%v", missing)
	_, headErr := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("b"), Key: aws.String("denied")})
	assert.True(t, isAccessDenied(headErr), "a HEAD's 403 has no body, and is a refusal: %v", headErr)

	// As verify --deep reads a chunk whose only copy is archived at its prior
	// key.
	_, _, err := ReadAtAlternates("missing", []string{"archived"}, get)
	_, _, ok := archivedObject(err)
	assert.True(t, ok, "a miss at its key and archived at its alternate is archived, not missing: %v", err)

	_, _, err = ReadAtAlternates("denied", []string{"archived"}, get)
	assert.True(t, isAccessDenied(err), "the key's denial comes first: %v", err)
	assert.ErrorAs(t, err, &state, "with the archived alternate as context: %v", err)
}

// TestDeepVerify_ArchivedAtItsPriorKey: verify --deep of a chunk whose only
// copy is archived at the key an earlier balance stored it at (#1637). S3
// answers its key 404, or 403 to a caller without s3:ListBucket, and the
// prior key 403 InvalidObjectState. Counted as a denial, the archived answer
// was passed over and the chunk reported missing (review round 2 of #1691).
func TestDeepVerify_ArchivedAtItsPriorKey(t *testing.T) {
	const prior = "uploads/u1/shard-0/chunk-rebalance-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, UploadID: "u1", Bucket: "b", Prefix: "uploads", ChecksumAlgorithm: "sha256",
		Chunks: []ChunkEntry{{ID: 0, S3Key: prior, Checksum: strings.Repeat("0", 64)}}}
	key := NewObjectKeys(m, m.Prefix).Key(prior)
	require.Equal(t, "uploads/"+prior, key, "the chunk's key, with its prior key as an alternate")
	for name, atKey := range map[string]s3Answer{
		"a miss at its key":   {http.StatusNotFound, "NoSuchKey"},
		"a denial at its key": {http.StatusForbidden, "AccessDenied"},
	} {
		t.Run(name, func(t *testing.T) {
			c := answersClient(t, s3Answers{key: atKey, prior: {http.StatusForbidden, "InvalidObjectState"}})
			res, err := NewDeepVerifier(m, c).VerifyChunks(context.Background())
			require.NoError(t, err)
			require.Len(t, res.Chunks, 1)
			assert.Equal(t, ChunkVerifyArchived, res.Chunks[0].Status, "%+v", res.Chunks[0])
		})
	}
}
