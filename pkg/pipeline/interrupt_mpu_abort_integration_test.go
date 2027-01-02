//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// holdUploadParts holds every UploadPart request until the request is
// cancelled, and counts the multipart uploads created: an upload interrupted
// while a chunk is part way through its multipart upload.
type holdUploadParts struct {
	next    http.RoundTripper
	created atomic.Int32 // CreateMultipartUpload requests
	held    atomic.Int32 // UploadPart requests held
}

func (h *holdUploadParts) RoundTrip(r *http.Request) (*http.Response, error) {
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		h.created.Add(1)
	case r.Method == http.MethodPut && q.Has("partNumber") && q.Has("uploadId"):
		h.held.Add(1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return h.next.RoundTrip(r)
}

// TestUpload_InterruptAbortsOpenMultipartUploads pins #1437. An interrupt
// (SIGINT or SIGTERM in the CLI cancels the run's context) left the chunk
// multipart uploads in flight open: the SDK aborts a failed multipart upload on
// the caller's context unless FailTimeout is set, and that context is the one
// the interrupt cancelled, so the abort never reached S3. The parts stay billed
// and no object listing shows them. Both upload paths are covered: the SDK
// transfer manager, and the basic transporter the CLI uses by default.
//
// ListMultipartUploads needs s3:ListBucketMultipartUploads, which the real-AWS
// CI role isn't granted, so this runs against the emulator only.
func TestUpload_InterruptAbortsOpenMultipartUploads(t *testing.T) {
	if substrateURL == "" {
		t.Skip("ListMultipartUploads needs s3:ListBucketMultipartUploads; emulator only")
	}
	const bucket, region = "cargoship-pipeline-test", "us-east-1"
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	require.NoError(t, err)
	pathStyle := func(o *s3.Options) { o.UsePathStyle = true }
	plain := s3.NewFromConfig(cfg, pathStyle)

	for _, tc := range []struct {
		name        string
		transporter bool
	}{
		{name: "sdk transfer manager"},
		{name: "basic transporter", transporter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hold := &holdUploadParts{next: http.DefaultTransport}
			held := s3.NewFromConfig(cfg, pathStyle, func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: hold} })

			// One chunk of about 20 MiB of incompressible data: over the 16 MiB
			// multipart threshold, so it goes up in 5 MiB parts.
			src := t.TempDir()
			writePrefixedFiles(t, src, "m", 10, 2<<20)
			prefix := fmt.Sprintf("interrupt-mpu-%d", time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })

			pcfg := &PipelineConfig{
				ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
				S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
				UseRealS3: true, S3Client: held, S3PartSize: 5 << 20,
				UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
				PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
				CleanupOnFailure: true,
				SourcePath:       src, DirectUploadMaxFiles: 1,
				ChunkingConfig: &chunking.ChunkingConfig{
					Workers: 1, AvailableMemory: 1 << 30,
					TargetChunkSize: 32 << 20, MinChunkSize: 24 << 20, MaxChunkSize: 32 << 20,
				},
				EnableMultiPrefix: true, ShardCount: 1, WorkersPerPrefix: 1,
			}
			if tc.transporter {
				tr, err := NewPipelineTransporter(TransporterConfig{
					Type: TransporterBasic, S3Client: held,
					S3Config: awsconfig.S3Config{Bucket: bucket, MultipartChunkSize: 5 << 20, Concurrency: 2},
				})
				require.NoError(t, err)
				pcfg.Transporter = tr
			}
			p, err := NewPipeline(pcfg)
			require.NoError(t, err)

			runCtx, interrupt := context.WithCancel(ctx)
			defer interrupt()
			done := make(chan *Result, 1)
			go func() {
				r, _ := runClosed(runCtx, p, src)
				done <- r
			}()

			require.Eventually(t, func() bool { return hold.held.Load() > 0 }, 30*time.Second, 10*time.Millisecond,
				"the test needs a chunk part way through its multipart upload")
			interrupt()
			var result *Result
			select {
			case result = <-done:
			case <-time.After(60 * time.Second):
				t.Fatal("Run did not return after its context was cancelled")
			}
			require.NotNil(t, result)
			assert.True(t, result.Interrupted, "the run was interrupted")
			require.Positive(t, hold.created.Load(), "the chunk must have gone up as a multipart upload")

			out, err := plain.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{
				Bucket: aws.String(bucket), Prefix: aws.String(prefix + "/"),
			})
			require.NoError(t, err)
			var open []string
			for _, u := range out.Uploads {
				open = append(open, aws.ToString(u.Key))
				_, _ = plain.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
					Bucket: aws.String(bucket), Key: u.Key, UploadId: u.UploadId,
				})
			}
			assert.Empty(t, open, "an interrupted run must abort the multipart uploads it had in flight; "+
				"an open one keeps its parts billed and is invisible to an object listing")
		})
	}
}
