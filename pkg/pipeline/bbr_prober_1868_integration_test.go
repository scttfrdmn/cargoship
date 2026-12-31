//go:build integration

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	s3transport "github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// refusingTransporter is a transporter that refuses every chunk, or, when
// hold is set, takes none until the run ends. It closes entered on the first
// chunk it's given.
type refusingTransporter struct {
	hold    bool
	entered chan struct{}
	once    sync.Once
}

// Upload reads and refuses the chunk, or, when hold is set, waits for the run
// to end.
func (f *refusingTransporter) Upload(ctx context.Context, a s3transport.Archive) (*s3transport.UploadResult, error) {
	f.once.Do(func() { close(f.entered) })
	if f.hold {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	// The whole stream, so the uploader doesn't retry it (#901).
	if _, err := io.Copy(io.Discard, a.Reader); err != nil {
		return nil, err
	}
	return nil, errors.New("refused by the test transporter")
}

// GetConfig returns the zero config.
func (f *refusingTransporter) GetConfig() awsconfig.S3Config { return awsconfig.S3Config{} }

// TestRun_StopsItsBBRProberHoweverItEnds pins #1868. With optimization on, as
// `cargoship upload` has by default, the multi-prefix uploader paces chunks
// through a BBR prober whose loop ticks at 10 Hz. The stage started it on
// context.Background() when it was built, and only the stage's Stop stopped
// it, which nothing called. So every run left one running: cmd's integration
// run ended with 379 of them. Here each run in one process is checked to
// leave no goroutine of its own behind, prober included, whether it stores
// its chunks, fails one, or is interrupted with a chunk in flight.
func TestRun_StopsItsBBRProberHoweverItEnds(t *testing.T) {
	bucket := os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	cfg, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(region))
	require.NoError(t, err)

	cases := []struct {
		name     string
		sharding bool
		tr       *refusingTransporter
		check    func(t *testing.T, r *Result, err error)
	}{
		{name: "stored, archiver sharding", sharding: true, check: func(t *testing.T, r *Result, err error) {
			require.NoError(t, err)
			require.True(t, r.Success, "errors: %v", r.Errors)
		}},
		{name: "stored, prefix router", check: func(t *testing.T, r *Result, err error) {
			require.NoError(t, err)
			require.True(t, r.Success, "errors: %v", r.Errors)
		}},
		{name: "a chunk failed", sharding: true, tr: &refusingTransporter{}, check: func(t *testing.T, r *Result, err error) {
			require.NoError(t, err)
			require.False(t, r.Success)
			require.False(t, r.Interrupted)
		}},
		{name: "interrupted", sharding: true, tr: &refusingTransporter{hold: true}, check: func(t *testing.T, r *Result, err error) {
			require.NoError(t, err)
			require.True(t, r.Interrupted, "errors: %v", r.Errors)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testutil.RequireNoGoroutineLeak(t)
			// A transport of the test's own, so its cleanup can close the
			// connections it keeps alive, and the emulator's goroutines
			// serving them end before the check.
			tr := http.DefaultTransport.(*http.Transport).Clone()
			t.Cleanup(tr.CloseIdleConnections)
			client := s3.NewFromConfig(cfg, func(o *s3.Options) {
				o.UsePathStyle = substrateURL != ""
				o.HTTPClient = &http.Client{Transport: tr}
			})

			src := t.TempDir()
			writeRandomFiles(t, src, "f", 4, 8*1024)
			pc := &PipelineConfig{
				ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
				S3Bucket: bucket, S3Prefix: fmt.Sprintf("bbr-prober-%d", time.Now().UnixNano()), S3Region: region,
				UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
				UploadID:       fmt.Sprintf("u-%d", time.Now().UnixNano()),
				EnableManifest: true, SourcePath: src,
				EnableMultiPrefix: true, EnableArchiverSharding: tc.sharding, ShardCount: 4, WorkersPerPrefix: 1,
				DirectUploadMaxFiles: 1, // the chunked path: direct mode has no pacer
				EnableOptimization:   true, CongestionControl: "bbr",
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.tr != nil {
				tc.tr.entered = make(chan struct{})
				pc.Transporter = tc.tr
				if tc.tr.hold {
					go func() {
						select {
						case <-tc.tr.entered:
							cancel()
						case <-ctx.Done():
						}
					}()
				}
			}

			p, err := NewPipeline(pc)
			require.NoError(t, err)
			r, err := runClosed(ctx, p, src)
			tc.check(t, r, err)
			if tc.tr != nil {
				select {
				case <-tc.tr.entered:
				default:
					t.Fatal("the run never gave the transporter a chunk")
				}
			}
		})
	}
}
