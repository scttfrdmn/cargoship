//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// killedBeforeItsFirstSave refuses every PUT of a partial manifest, so an
// interrupted run leaves none, as a run killed (SIGKILL, a crash, a power
// loss) before its first partial-manifest save does, and passes the rest on.
type killedBeforeItsFirstSave struct{ next http.RoundTripper }

func (k killedBeforeItsFirstSave) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+manifest.PartialManifestFileNameGZ) {
		body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`
		return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Proto: "HTTP/1.1", ProtoMajor: 1,
			ProtoMinor: 1, Header: http.Header{"Content-Type": {"application/xml"}}, Body: io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)), Request: r}, nil
	}
	return k.next.RoundTrip(r)
}

// allKeys lists every object under prefix, paginated.
func (f *modeFixture) allKeys(t *testing.T, prefix string) []string {
	t.Helper()
	var keys []string
	pages := s3.NewListObjectsV2Paginator(f.plain, &s3.ListObjectsV2Input{Bucket: aws.String(f.bucket), Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(f.ctx)
		require.NoError(t, err)
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys
}

// lastModified is S3's LastModified of the one object under prefix whose key
// ends in suffix.
func (f *modeFixture) lastModified(t *testing.T, prefix, suffix string) time.Time {
	t.Helper()
	var at time.Time
	pages := s3.NewListObjectsV2Paginator(f.plain, &s3.ListObjectsV2Input{Bucket: aws.String(f.bucket), Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(f.ctx)
		require.NoError(t, err)
		for _, o := range page.Contents {
			if strings.HasSuffix(aws.ToString(o.Key), suffix) {
				require.True(t, at.IsZero(), "one object under %s ends in %s", prefix, suffix)
				at = aws.ToTime(o.LastModified)
			}
		}
	}
	require.False(t, at.IsZero(), "an object under %s ends in %s, with a LastModified", prefix, suffix)
	return at
}

// TestResume_SweepsAStoppedDirectRunUnderAnInnerDoubleSlash pins #2052.
// s3://b/x//y gives the prefix x//y, and the upload's manifests are keyed
// under x//y/uploads/<id>/, the root a resume sweeps (#2043). The direct
// uploader path.Join-ed the prefix, so it stored each file under
// x/y/uploads/<id>/files/…, outside that root. A stopped direct run's file
// that no manifest names, one the source no longer has, was never swept:
// billed, and named nowhere. Each file is under the manifest's root now, the
// resume sweeps the stopped run's, and every object of the upload is there.
func TestResume_SweepsAStoppedDirectRunUnderAnInnerDoubleSlash(t *testing.T) {
	const files, storedFirst = 8, 3
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "d", files, 8*1024)
	top := fmt.Sprintf("resume-direct-inner-2052-%d", time.Now().UnixNano())
	prefix := top + "//y"
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, DirectUploadWorkers: 1,
		ForceDirectUpload: true, EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	}

	// The stopped run stores storedFirst files, d00000 first, and saves no
	// partial manifest.
	gate := &directPutGate{next: killedBeforeItsFirstSave{next: http.DefaultTransport}, allow: storedFirst}
	first := base
	first.S3Client = f.client(gate)
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = runClosed(ctx, p, src)
	}()
	require.Eventually(t, func() bool {
		_, done, held := gate.state()
		return done == storedFirst && held > 0
	}, 30*time.Second, 10*time.Millisecond, "the first run must store %d files and be holding the next", storedFirst)
	cancel()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	sent, _, _ := gate.state()
	var gone string
	for _, path := range sent {
		if strings.HasSuffix(path, "/d00000.dat") {
			gone = path
		}
	}
	require.NotEmpty(t, gone, "the stopped run stored d00000.dat: %v", sent)
	_, err = manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.Error(t, err, "the stopped run saved no partial manifest")

	// The file is gone from the source before the resume, so the resume
	// stores no copy of it, and the stopped run's is named by no manifest.
	require.NoError(t, os.Remove(filepath.Join(src, "d00000.dat")))
	// S3 dates an object to the second, and the sweep takes one from the
	// second the resume started on for the resume's own. So the resume starts
	// in a later second than S3 dated the stopped run's copy to, whatever the
	// skew between the two clocks (#2182). #2203: that second is S3's, worked
	// out from the Date of a response, which S3 gives to the second, so the
	// sweep's cutoff can be up to a second before the resume's start, and
	// this wait is by this host's clock, which can be a second ahead of S3's:
	// the resume starts three seconds after the copy's.
	wait := time.Until(time.Now().Truncate(time.Second).Add(1100 * time.Millisecond))
	if s3Wait := time.Until(f.lastModified(t, top+"/", "/d00000.dat").Truncate(time.Second).Add(3100 * time.Millisecond)); s3Wait > wait {
		wait = s3Wait
	}
	time.Sleep(wait)

	cfg := resumeConfig(t, base, uploadID)
	cfg.S3Client = f.client(http.DefaultTransport)
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	assert.Equal(t, int64(1), r.Swept.Objects, "the resume sweeps the stopped run's copy of d00000.dat (%s)", gone)

	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	require.Len(t, m.Files, files-1)
	named := map[string]bool{}
	for _, fe := range m.Files {
		named[fe.S3Key] = true
	}
	root := manifest.UploadKey(prefix, uploadID, "")
	for _, k := range f.allKeys(t, top+"/") {
		assert.True(t, strings.HasPrefix(k, root), "%s is under the upload's root %s", k, root)
		if !strings.HasPrefix(k[strings.LastIndex(k, "/")+1:], "manifest") {
			assert.True(t, named[k], "%s is named by the manifest", k)
		}
	}
}
