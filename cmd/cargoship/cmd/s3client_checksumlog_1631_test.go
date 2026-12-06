package cmd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// rangedGetServer answers every request as S3 answers a ranged GET: 206 with
// the bytes asked for and no checksum header, since S3 sends none for a range.
func rangedGetServer(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-3/14")
		w.Header().Set("Content-Length", "4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("carg"))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// TestS3Clients_RangedGetWritesNothingToStderr pins #1631: the SDK's checksum
// middleware logged "Response has no supported checksum. Not validating
// response payload." at debug level, through the default logger on stderr,
// for each GET that carries no checksum, which a ranged GET never does. So
// restore, ghostship run, fleet status and delete printed SDK debug lines
// without --verbose, into agent logs. Each way the CLI builds an S3 client now
// turns that log off.
func TestS3Clients_RangedGetWritesNothingToStderr(t *testing.T) {
	ctx := context.Background()
	clients := []struct {
		name   string
		client func(t *testing.T) *s3.Client
	}{
		{"newS3Client, the commands' client", func(t *testing.T) *s3.Client {
			cfg, err := loadAWSConfig(ctx, "us-east-1", "")
			require.NoError(t, err)
			return newS3Client(cfg)
		}},
		{"the client cache, upload's and resume's client", func(t *testing.T) *s3.Client {
			c, err := cargoconfig.GetOrCreateS3Client(ctx, "cargoship-test-bucket", "us-east-1", "", nil)
			require.NoError(t, err)
			return c
		}},
	}
	rangedGet := func(t *testing.T, c *s3.Client) {
		t.Helper()
		out, err := c.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String("cargoship-test-bucket"),
			Key:    aws.String("uploads/u/chunks/c.tar.zst"),
			Range:  aws.String("bytes=0-3"),
		})
		require.NoError(t, err)
		body, err := io.ReadAll(out.Body)
		require.NoError(t, err)
		require.NoError(t, out.Body.Close())
		require.Equal(t, "carg", string(body))
	}

	for _, tt := range clients {
		t.Run(tt.name, func(t *testing.T) {
			configHome(t, "")
			rangedGetServer(t)
			stderr := captureStderr(t, func() { rangedGet(t, tt.client(t)) })
			assert.Empty(t, stderr, "a ranged GET wrote to stderr")
		})
	}

	// The control: a client built without the option logs the line, so the
	// server above does draw it and the rows above aren't empty by luck.
	t.Run("an SDK client without the option", func(t *testing.T) {
		configHome(t, "")
		rangedGetServer(t)
		stderr := captureStderr(t, func() {
			cfg, err := loadAWSConfig(ctx, "us-east-1", "")
			require.NoError(t, err)
			rangedGet(t, s3.NewFromConfig(cfg))
		})
		assert.Contains(t, stderr, "Response has no supported checksum")
	})
}
