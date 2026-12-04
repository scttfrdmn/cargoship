//go:build integration

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// loseFinalManifestResponse stores the run's first final-manifest PUT, then
// drops the response as a reset connection would, so the SDK retries a write
// that succeeded.
type loseFinalManifestResponse struct {
	next http.RoundTripper
	key  string // the final manifest's key; both URL styles end with it

	mu   sync.Mutex
	lost bool
}

func (h *loseFinalManifestResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := h.next.RoundTrip(r)
	if err != nil || r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/"+h.key) {
		return resp, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lost || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	h.lost = true
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return nil, errors.New("read tcp: connection reset by peer (cargoship-test #1515)")
}

// TestUpload_LostManifestResponseIsOurs pins #1515: the final manifest is
// written with If-None-Match: * (#1436). When the first PUT stored it but its
// response was lost, the SDK's retry got 412, and the run reported its own
// manifest as another upload's: it failed, and a retrying caller uploaded the
// data again under a new ID. A manifest at the key that is byte for byte the
// one this run wrote is this run's.
func TestUpload_LostManifestResponseIsOurs(t *testing.T) {
	e := newCollisionEnv(t)
	prefix := fmt.Sprintf("lost-manifest-response-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("20261204-%d", time.Now().UnixNano())
	manifestKey := manifest.UploadKey(prefix, uploadID, manifest.ManifestFileNameGZ)

	hook := &loseFinalManifestResponse{next: http.DefaultTransport, key: manifestKey}
	hooked := s3.NewFromConfig(e.cfg, e.pathStyle, func(o *s3.Options) {
		o.HTTPClient = &http.Client{Transport: hook}
		o.RetryMaxAttempts = 3
	})

	src := t.TempDir()
	writePrefixedFiles(t, src, "lost", 12, 32<<10)
	r, err := e.upload(t, hooked, src, prefix, uploadID)
	require.NoError(t, err)
	require.NotNil(t, r)
	hook.mu.Lock()
	lost := hook.lost
	hook.mu.Unlock()
	require.True(t, lost, "the test must have dropped the final manifest PUT's response")
	assert.True(t, r.Success, "a manifest this run stored is not another upload's: %v", r.Errors)

	m, err := manifest.DownloadFromS3(context.Background(), e.plain, e.bucket, prefix, uploadID)
	require.NoError(t, err)
	assert.Len(t, m.Files, 12)
	partial := manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ)
	_, herr := e.plain.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(partial)})
	assert.Error(t, herr, "a completed upload removes its partial manifest")
}
