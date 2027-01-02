//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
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

// refuseFinalManifest is a transport in front of the emulator that answers the
// final manifest's write, a PUT of manifest.json.gz with If-None-Match: *,
// with 403 AccessDenied, as S3 does to a role without s3:PutObject on the
// manifest's key, and sends the rest on. It calls before first, once the
// savers have halted, since the write follows haltSavers.
type refuseFinalManifest struct {
	next   http.RoundTripper
	before func()
	n      atomic.Int32
}

func (c *refuseFinalManifest) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ) ||
		r.Header.Get("If-None-Match") != "*" {
		return c.next.RoundTrip(r)
	}
	c.n.Add(1)
	c.before()
	body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`
	return &http.Response{
		StatusCode: http.StatusForbidden, Status: "403 Forbidden", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:  http.Header{"Content-Type": []string{"application/xml"}},
		Body:    io.NopCloser(strings.NewReader(body)),
		Request: r, ContentLength: int64(len(body)),
	}, nil
}

// TestResume_ARefusedFinalManifestWriteKeepsTheState pins #1899 end to end. A
// run with cleanup off (`create upload --cleanup-on-failure=false`) whose
// every chunk is stored, and whose final manifest's write S3 refuses, kept
// only its chunks: billed, named by nothing, and not resumable, as
// `cargoship resume <id>` said "state file not found". keepResumeState ran
// only when a chunk or the scan failed, and the savers' first save loses to
// haltSavers in a one-chunk run (#1827), as it did in 19 of 20 runs here.
// The test drops what a winning save stored before the refusal, so it doesn't
// depend on that race. The run now keeps its partial manifest and its local
// state, and the resume writes the final manifest, naming every file.
func TestResume_ARefusedFinalManifestWriteKeepsTheState(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	const files = 3
	want := make([]string, 0, files)
	for i := range files {
		name := fmt.Sprintf("f%d.txt", i)
		want = append(want, name)
		require.NoError(t, os.WriteFile(filepath.Join(src, name),
			[]byte(fmt.Sprintf("cargoship-test refused-final-write-1899 %d\n", i)), 0o600))
	}
	prefix := fmt.Sprintf("refused-final-write-1899-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	// What the savers stored, should one have beaten haltSavers.
	dropSaved := func() {
		_ = resume.RemoveStateAsAsked(id, io.Discard)
		_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ))})
		assert.NoError(t, err)
	}
	refused := &refuseFinalManifest{next: http.DefaultTransport, before: dropSaved}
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
	require.False(t, result.Success, "S3 refused the final manifest")
	require.False(t, result.Interrupted, "the run failed; it wasn't interrupted")
	require.Positive(t, refused.n.Load(), "the run sent its final manifest")
	require.Equal(t, 1, result.ChunksUploaded, "one chunk, stored, as in the issue's repro: errors %v", result.Errors)

	_, err = resume.LoadState(id)
	require.NoError(t, err, "the run kept the local state `cargoship resume` reads")

	out, err := runResumeCmd(t, id)
	require.NoError(t, err, "the resume completes the upload: %s", out)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err, "the resume wrote the final manifest: %s", out)
	got := make([]string, 0, len(m.Files))
	for _, f := range m.Files {
		got = append(got, filepath.Base(f.Path))
		assert.NotEmpty(t, f.S3Key, "%s is in a stored chunk", f.Path)
	}
	sort.Strings(got)
	assert.Equal(t, want, got, "the final manifest names every file")
}
