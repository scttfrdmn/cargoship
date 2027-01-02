//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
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

// holdChunkWrites holds each chunk write, a whole PUT or a part, until the
// request's context ends, and records when that was.
type holdChunkWrites struct {
	next    http.RoundTripper
	created atomic.Int32 // CreateMultipartUpload requests for a chunk
	held    atomic.Int32 // chunk writes held
	ended   atomic.Int64 // when a held write's context ended, in UnixNano
}

func (h *holdChunkWrites) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.Contains(r.URL.Path, "/chunk-") {
		return h.next.RoundTrip(r)
	}
	if r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
		h.created.Add(1)
		return h.next.RoundTrip(r)
	}
	if r.Method != http.MethodPut {
		return h.next.RoundTrip(r)
	}
	h.held.Add(1)
	<-r.Context().Done()
	h.ended.CompareAndSwap(0, time.Now().UnixNano())
	if r.Body != nil {
		_ = r.Body.Close()
	}
	return nil, r.Context().Err()
}

// TestRun_CancelEndsItsInFlightChunkWrites pins #1983: a chunk write in
// flight when the run's context is cancelled ends with it, on every upload
// path, and a chunk that went up as a multipart upload leaves none open.
// The staging, adaptive and optimized transporters are built on
// context.Background(), which #1983 suspected kept their requests going;
// each request takes the context of the call that makes it.
func TestRun_CancelEndsItsInFlightChunkWrites(t *testing.T) {
	if substrateURL == "" {
		t.Skip("ListMultipartUploads needs s3:ListBucketMultipartUploads; emulator only")
	}
	const bucket, region = "cargoship-pipeline-test", "us-east-1"
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	require.NoError(t, err)
	pathStyle := func(o *s3.Options) { o.UsePathStyle = true }
	plain := s3.NewFromConfig(cfg, pathStyle)

	for _, transporter := range []TransporterType{"", TransporterBasic, TransporterStaging, TransporterAdaptive, TransporterOptimized} {
		for _, size := range []struct {
			name      string
			multipart bool
		}{{"a whole PUT", false}, {"a multipart upload", true}} {
			name := string(transporter)
			if name == "" {
				name = "sdk transfer manager"
			}
			t.Run(name+", "+size.name, func(t *testing.T) {
				hold := &holdChunkWrites{next: http.DefaultTransport}
				held := s3.NewFromConfig(cfg, pathStyle, func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: hold} })

				// One chunk: about 20 MiB of incompressible data goes up in 5
				// MiB parts, 2 MiB goes up whole. More than one file, so the
				// files are packed into a chunk, not each uploaded directly.
				src := t.TempDir()
				files, fileSize := 2, 1<<20
				if size.multipart {
					files, fileSize = 10, 2<<20
				}
				writePrefixedFiles(t, src, "c", files, fileSize)
				prefix := fmt.Sprintf("cancel-inflight-1983-%d", time.Now().UnixNano())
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
				if transporter != "" {
					tr, err := NewPipelineTransporter(TransporterConfig{
						Type: transporter, S3Client: held,
						S3Config: awsconfig.S3Config{Bucket: bucket, MultipartChunkSize: 5 << 20, Concurrency: 2},
					})
					require.NoError(t, err)
					pcfg.Transporter = tr
				}
				p, err := NewPipeline(pcfg)
				require.NoError(t, err)

				runCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				done := make(chan *Result, 1)
				go func() {
					r, _ := runClosed(runCtx, p, src)
					done <- r
				}()

				require.Eventually(t, func() bool { return hold.held.Load() > 0 }, 30*time.Second, 10*time.Millisecond,
					"the test needs a chunk write in flight")
				cancelled := time.Now()
				cancel()
				require.Eventually(t, func() bool { return hold.ended.Load() != 0 }, 5*time.Second, 10*time.Millisecond,
					"the held chunk write's context didn't end with the run's")
				t.Logf("the held write's context ended %v after the run's", time.Unix(0, hold.ended.Load()).Sub(cancelled))

				var result *Result
				select {
				case result = <-done:
				case <-time.After(60 * time.Second):
					t.Fatal("Run did not return after its context was cancelled")
				}
				require.NotNil(t, result)
				assert.True(t, result.Interrupted, "the run was interrupted")
				assert.Equal(t, size.multipart, hold.created.Load() > 0, "the chunk's write was a multipart upload")

				// The emulator ignores Prefix on ListMultipartUploads (#1742), so
				// only this run's are counted.
				out, err := plain.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket)})
				require.NoError(t, err)
				var open []string
				for _, u := range out.Uploads {
					if strings.HasPrefix(aws.ToString(u.Key), prefix+"/") {
						open = append(open, aws.ToString(u.Key))
						_, _ = plain.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
							Bucket: aws.String(bucket), Key: u.Key, UploadId: u.UploadId,
						})
					}
				}
				assert.Empty(t, open, "a cancelled run aborts the multipart uploads it had in flight")
			})
		}
	}
}
