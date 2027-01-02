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
// 403 as a refusal, so a read passed an archived object over as "not there
// for this caller" (review round 2 of #1691). Only the AccessDenied and
// Forbidden codes are a denial now, and a bare 403 only when the error
// carries no code.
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

}
