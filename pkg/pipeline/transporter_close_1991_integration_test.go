//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	s3transport "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// chunkWrites1991 answers each chunk write as the run's outcome needs: through
// to S3, refused, or held until the request's context ends.
type chunkWrites1991 struct {
	next   http.RoundTripper
	refuse bool
	hold   chan struct{} // closed once a write is held; nil to hold none
}

func (c *chunkWrites1991) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/chunk-") {
		return c.next.RoundTrip(r)
	}
	switch {
	case c.refuse:
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return &http.Response{
			StatusCode: http.StatusForbidden, Status: "403 Forbidden", Request: r,
			Header: http.Header{"Content-Type": []string{"application/xml"}},
			Body: io.NopCloser(strings.NewReader(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>cargoship-test 1991: chunk writes are refused</Message></Error>`)),
		}, nil
	case c.hold != nil:
		select {
		case <-c.hold:
		default:
			close(c.hold)
		}
		<-r.Context().Done()
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, r.Context().Err()
	}
	return c.next.RoundTrip(r)
}

// leftOver ignores the goroutines a run leaves that aren't its transporter's:
// those running when the test started, and the HTTP client's and the
// in-process emulator's connections.
func leftOver(current goleak.Option) []goleak.Option {
	return []goleak.Option{
		current,
		goleak.IgnoreAnyFunction("net/http.(*persistConn).readLoop"),
		goleak.IgnoreAnyFunction("net/http.(*persistConn).writeLoop"),
		goleak.IgnoreAnyFunction("net/http.(*conn).serve"),
		goleak.IgnoreAnyFunction("internal/poll.runtime_pollWait"),
	}
}

// TestRun_EndsItsTransportersGoroutines pins #1991: a staging or adaptive
// transporter from NewPipelineTransporter starts goroutines as it is built,
// on context.Background(), and the adapter it came in hid the Stop that ends
// them, so they ran until the process exited: 8 for staging, 17 for
// adaptive, after every run. A run now ends them as it returns, whether it
// stored the upload, failed or was cancelled. The basic transporter, which
// starts none, is the control.
func TestRun_EndsItsTransportersGoroutines(t *testing.T) {
	if substrateURL == "" {
		t.Skip("needs the emulator")
	}
	const bucket, region = "cargoship-pipeline-test", "us-east-1"
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	require.NoError(t, err)

	for _, typ := range []TransporterType{TransporterBasic, TransporterStaging, TransporterAdaptive} {
		for _, outcome := range []string{"stored", "failed", "cancelled"} {
			t.Run(string(typ)+", "+outcome, func(t *testing.T) {
				current := goleak.IgnoreCurrent()
				writes := &chunkWrites1991{next: http.DefaultTransport, refuse: outcome == "failed"}
				if outcome == "cancelled" {
					writes.hold = make(chan struct{})
				}
				client := s3.NewFromConfig(cfg, func(o *s3.Options) {
					o.UsePathStyle = true
					o.HTTPClient = &http.Client{Transport: writes}
				})
				tr, err := NewPipelineTransporter(TransporterConfig{
					Type: typ, S3Client: client,
					S3Config: awsconfig.S3Config{Bucket: bucket, MultipartChunkSize: 5 << 20, Concurrency: 2},
				})
				require.NoError(t, err)

				result := runWith1991(t, ctx, client, tr, bucket, region, writes.hold)
				switch outcome {
				case "stored":
					require.True(t, result.Success, "the run stores the upload: %v", result.Errors)
				case "failed":
					require.False(t, result.Success, "the run fails")
				case "cancelled":
					require.True(t, result.Interrupted, "the run was interrupted")
				}
				assert.NoError(t, goleak.Find(leftOver(current)...),
					"the run's transporter still has goroutines running after it")
			})
		}
	}
}

// TestRun_AClosedTransporterStillUploads pins #1991's fix the other way: a
// run ends its transporter's background goroutines, but the transporter
// still uploads, as those goroutines never took part in an upload. So a
// caller that runs a second pipeline with it, a resume or the next upload,
// stores that upload.
func TestRun_AClosedTransporterStillUploads(t *testing.T) {
	if substrateURL == "" {
		t.Skip("needs the emulator")
	}
	const bucket, region = "cargoship-pipeline-test", "us-east-1"
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	for _, typ := range []TransporterType{TransporterStaging, TransporterAdaptive} {
		t.Run(string(typ), func(t *testing.T) {
			tr, err := NewPipelineTransporter(TransporterConfig{
				Type: typ, S3Client: client,
				S3Config: awsconfig.S3Config{Bucket: bucket, MultipartChunkSize: 5 << 20, Concurrency: 2},
			})
			require.NoError(t, err)
			for run := 1; run <= 2; run++ {
				result := runWith1991(t, ctx, client, tr, bucket, region, nil)
				require.True(t, result.Success, "run %d stores its upload: %v", run, result.Errors)
			}
		})
	}
}

// runWith1991 runs a pipeline that uploads one chunk through tr. When hold
// is set, it cancels the run once a chunk write is held.
func runWith1991(t *testing.T, ctx context.Context, client *s3.Client, tr s3transport.BasicTransporter, bucket, region string,
	hold chan struct{}) *Result {
	t.Helper()
	src := t.TempDir()
	writePrefixedFiles(t, src, "g", 2, 1<<20)
	prefix := fmt.Sprintf("transporter-close-1991-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
		UseRealS3: true, S3Client: client, S3PartSize: 5 << 20,
		UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		CleanupOnFailure: true,
		SourcePath:       src, DirectUploadMaxFiles: 1,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 1, AvailableMemory: 1 << 30,
			TargetChunkSize: 32 << 20, MinChunkSize: 24 << 20, MaxChunkSize: 32 << 20,
		},
		EnableMultiPrefix: true, ShardCount: 1, WorkersPerPrefix: 1,
		Transporter: tr,
	})
	require.NoError(t, err)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan *Result, 1)
	go func() {
		r, _ := runClosed(runCtx, p, src)
		done <- r
	}()
	if hold != nil {
		select {
		case <-hold:
		case <-time.After(30 * time.Second):
			t.Fatal("no chunk write was held")
		}
		cancel()
	}
	select {
	case r := <-done:
		require.NotNil(t, r)
		return r
	case <-time.After(60 * time.Second):
		t.Fatal("Run did not return")
	}
	return nil
}
