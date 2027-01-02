//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// refuseChunks is a transport in front of the emulator that refuses every
// request for a chunk with 403 AccessDenied, which the SDK doesn't retry, and
// sends the rest on.
type refuseChunks struct {
	next http.RoundTripper
	n    atomic.Int32
}

func (c *refuseChunks) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.Contains(r.URL.Path, "/chunk-") {
		return c.next.RoundTrip(r)
	}
	c.n.Add(1)
	body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`
	return &http.Response{
		StatusCode: http.StatusForbidden, Status: "403 Forbidden", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:  http.Header{"Content-Type": []string{"application/xml"}},
		Body:    io.NopCloser(strings.NewReader(body)),
		Request: r, ContentLength: int64(len(body)),
	}, nil
}

// TestResume_AFailedRunWithCleanupOffKeepsItsState pins #1860 end to end. A
// failed run with cleanup off (`create upload --cleanup-on-failure=false`)
// keeps what it stored for a resume, and its partial manifest, but its local
// state was saved only by the savers, once the first chunk was stored. Here
// no chunk is stored: S3 refuses every one, so the savers never save, as
// when the first store lands just before haltSavers. `cargoship resume <id>`
// then said "state file not found". It now finds the state the failed run
// kept, and completes the upload.
func TestResume_AFailedRunWithCleanupOffKeepsItsState(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	const files = 3
	for i := range files {
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%d.txt", i)),
			[]byte(fmt.Sprintf("cargoship-test failed-run-1860 %d\n", i)), 0o600))
	}
	prefix := fmt.Sprintf("failed-keeps-state-1860-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	refused := &refuseChunks{next: http.DefaultTransport}
	client := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(substrateURL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.HTTPClient = &http.Client{Transport: refused} })
	cfg := pipeline.DefaultUploadConfig()
	cfg.ScannerWorkers, cfg.ArchiverWorkers, cfg.UploaderWorkers = 1, 2, 2
	cfg.S3Bucket, cfg.S3Prefix, cfg.S3Region, cfg.S3Client = e.bucket, prefix, testRegion, client
	cfg.S3StorageClass = "STANDARD"
	cfg.UploadID, cfg.SourcePath = id, src
	cfg.ShardCount = 2
	cfg.EnablePartialManifest = true
	cfg.CleanupOnFailure = false // create upload --cleanup-on-failure=false
	pipeline.RequireChunkedUpload(cfg)
	p, err := pipeline.NewPipeline(cfg)
	require.NoError(t, err)
	defer func() { _ = p.Close() }() // #3155 review, round 3: the lock of its upload's runs
	result, err := p.Run(context.Background(), src)
	require.NoError(t, err)
	require.NoError(t, p.Close(), "the run is done, and the resume below takes the lock it held")
	require.False(t, result.Success, "every chunk was refused")
	require.False(t, result.Interrupted, "the run failed; it wasn't interrupted")
	require.Positive(t, refused.n.Load(), "the run sent its chunks")

	out, err := runResumeCmd(t, id)
	require.NoError(t, err, "the failed run kept the local state `cargoship resume` reads: %s", out)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err, out)
	assert.Len(t, m.Files, files, "the resume stored every file")
}
