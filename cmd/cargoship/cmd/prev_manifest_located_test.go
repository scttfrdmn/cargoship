package cmd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// headStatus is a path-style S3 endpoint answering HEAD with a status per key
// (404 for any other key).
type headStatus map[string]int

func (h headStatus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	status, ok := h[key]
	if !ok {
		status = http.StatusNotFound
	}
	w.WriteHeader(status)
}

func headClient(t *testing.T, h headStatus) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{
		Region:           "us-east-1",
		BaseEndpoint:     aws.String(srv.URL),
		UsePathStyle:     true,
		Credentials:      credentials.NewStaticCredentialsProvider("test", "test", ""),
		RetryMaxAttempts: 1,
	})
}

// TestPrevManifestLocated pins #1087's check: the --prev-manifest upload must
// have a manifest, in any form or layout, in the destination. A missing one is
// a usage error. When the destination can't be checked, the location the
// manifest records decides.
func TestPrevManifestLocated(t *testing.T) {
	ctx := context.Background()
	prev := &manifest.Manifest{UploadID: "u1", Bucket: "elsewhere", Prefix: "old"}
	for name, h := range map[string]headStatus{
		"plaintext":             {"p/uploads/u1/" + manifest.ManifestFileNameGZ: http.StatusOK},
		"encrypted":             {"p/uploads/u1/" + manifest.EncryptedManifestFileNameGZ: http.StatusOK},
		"legacy slashed layout": {"p//uploads/u1/" + manifest.ManifestFileNameGZ: http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, prevManifestLocated(headClient(t, h), "b", "p")(ctx, prev),
				"an upload in the destination chains, whatever location it records")
		})
	}

	err := prevManifestLocated(headClient(t, headStatus{}), "b", "p")(ctx, prev)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUsage), "a parent the destination can't fetch is a usage error: %v", err)
	assert.Contains(t, err.Error(), "s3://elsewhere/old")

	// A write-only role can't HEAD: the recorded location decides.
	denied := headStatus{"p/uploads/u1/" + manifest.ManifestFileNameGZ: http.StatusForbidden}
	err = prevManifestLocated(headClient(t, denied), "b", "p")(ctx, prev)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUsage), "a parent recorded elsewhere is refused: %v", err)
	assert.Contains(t, err.Error(), "could not be checked")
	here := &manifest.Manifest{UploadID: "u1", Bucket: "b", Prefix: "p/"}
	assert.NoError(t, prevManifestLocated(headClient(t, denied), "b", "p")(ctx, here),
		"a parent recorded in the destination continues when the destination can't be checked")
}
