package s3optimization

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hostRecorder is an aws.HTTPClient that records the host of each request
// it is given and sends none of them, so a test can ask where a client
// would send a request without its leaving the machine.
type hostRecorder struct{ hosts []string }

// errNotSent is what hostRecorder answers every request with.
var errNotSent = errors.New("not sent: the test only records the host")

// Do records r's host and sends nothing.
func (h *hostRecorder) Do(r *http.Request) (*http.Response, error) {
	h.hosts = append(h.hosts, r.URL.Host)
	return nil, errNotSent
}

// loopback reports whether host, a request's host[:port], is this machine.
func loopback(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// TestTestClientsStayLocal pins #3074: the S3 client this package's unit
// tests build sent their GETs and PUTs of test-bucket's key1 and key2 to
// real S3, anonymously, to a bucket a stranger owns, which answered 403. A
// request is asked of the client with its HTTP client swapped for one that
// records the host and sends nothing, so the check itself reaches nowhere.
// createTestS3Client's own dial guard checks every test that uses it.
func TestTestClientsStayLocal(t *testing.T) {
	ctx := context.Background()
	rec := &hostRecorder{}
	c := createTestS3Client(t)
	swap := func(o *s3.Options) { o.HTTPClient, o.Retryer = rec, aws.NopRetryer{} }
	_, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("test-bucket"), Key: aws.String("key1")}, swap)
	require.ErrorIs(t, err, errNotSent)
	_, err = c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("test-bucket"), Key: aws.String("key2")}, swap)
	require.ErrorIs(t, err, errNotSent)
	require.Len(t, rec.hosts, 2, "each request was asked of the HTTP client")
	for _, h := range rec.hosts {
		assert.True(t, loopback(h), "a request would go to %s, not to this machine", h)
	}

	// Sent, a request reaches the local server, which refuses it as S3
	// refuses one, so the tests still take the optimizer's error paths.
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("test-bucket"), Key: aws.String("key1")})
	var api smithy.APIError
	require.ErrorAs(t, err, &api)
	assert.Equal(t, "AccessDenied", api.ErrorCode())
}
