//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	s3transport "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// sentRecorder2611 is a pipeline transporter that records, of each upload
// through next, the size it was given and what it reported.
type sentRecorder2611 struct {
	next s3transport.BasicTransporter
	mu   sync.Mutex
	got  []sent2611
}

// sent2611 is one upload a sentRecorder2611 recorded.
type sent2611 struct {
	key    string
	size   int64 // Archive.Size, as the uploader gave it
	result *s3transport.UploadResult
}

func (r *sentRecorder2611) Upload(ctx context.Context, a s3transport.Archive) (*s3transport.UploadResult, error) {
	res, err := r.next.Upload(ctx, a)
	if err == nil {
		r.mu.Lock()
		r.got = append(r.got, sent2611{key: a.Key, size: a.Size, result: res})
		r.mu.Unlock()
	}
	return res, err
}

func (r *sentRecorder2611) GetConfig() awsconfig.S3Config { return r.next.GetConfig() }

// TestRun_AStreamedChunkReportsTheBytesItSent pins #2611. The uploaders gave a
// pipeline chunk's transporter the size job.ArchiveSize held: 0 while the
// archiver ran, or the bytes it had archived, before compression, once it
// had finished. Never the object's length, it was what every transporter the
// factory makes, the staging and adaptive ones uploading through the basic
// one, reported the upload's throughput, tracing and log figures from. A
// streamed chunk is given no size, and the figures are of the bytes its body
// sent: the throughput over the duration is the length of the object
// stored.
func TestRun_AStreamedChunkReportsTheBytesItSent(t *testing.T) {
	if substrateURL == "" {
		t.Skip("needs the emulator")
	}
	const bucket, region = "cargoship-pipeline-test", "us-east-1"
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	for _, typ := range []TransporterType{TransporterBasic, TransporterStaging, TransporterAdaptive, TransporterOptimized} {
		t.Run(string(typ), func(t *testing.T) {
			tr, err := NewPipelineTransporter(TransporterConfig{
				Type: typ, S3Client: client,
				S3Config: awsconfig.S3Config{Bucket: bucket, MultipartChunkSize: 5 << 20, Concurrency: 2},
			})
			require.NoError(t, err)
			if a, ok := tr.(*transporterAdapter); ok {
				t.Cleanup(func() { _ = a.Close() })
			}
			rec := &sentRecorder2611{next: tr}

			// Two files of text, 2 MiB in all, which compress to a chunk of a
			// few KiB.
			src := t.TempDir()
			var archived int64
			for i := range 2 {
				body := strings.Repeat(fmt.Sprintf("cargoship-test 2611 line of file %d\n", i), 1<<20/36)
				require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%d.txt", i)), []byte(body), 0o600))
				archived += int64(len(body))
			}
			prefix := fmt.Sprintf("transporter-sent-2611-%s-%d", typ, time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
			p, err := NewPipeline(&PipelineConfig{
				ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
				S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
				UseRealS3: true, S3Client: client, S3PartSize: 5 << 20,
				UploadID: uploadID, EnableManifest: true,
				LocalStateSaveInterval: time.Hour,
				SourcePath:             src, DirectUploadMaxFiles: 1,
				ChunkingConfig: &chunking.ChunkingConfig{
					Workers: 1, AvailableMemory: 1 << 30,
					TargetChunkSize: 32 << 20, MinChunkSize: 24 << 20, MaxChunkSize: 32 << 20,
				},
				EnableMultiPrefix: true, ShardCount: 1, WorkersPerPrefix: 1,
				Transporter: rec,
			})
			require.NoError(t, err)
			result, err := runClosed(ctx, p, src)
			require.NoError(t, err)
			require.True(t, result.Success, "the run stores the upload: %v", result.Errors)

			rec.mu.Lock()
			defer rec.mu.Unlock()
			require.Len(t, rec.got, 1, "one chunk, through the transporter")
			got := rec.got[0]
			head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(got.key)})
			require.NoError(t, err)
			stored := aws.ToInt64(head.ContentLength)
			require.Less(t, stored, archived/10, "the chunk is compressed")

			assert.Zero(t, got.size, "a streamed chunk is given no size: none is known until it is sent")
			require.Positive(t, got.result.Duration)
			sent := got.result.Throughput * got.result.Duration.Seconds() * (1024 * 1024)
			assert.InEpsilon(t, float64(stored), sent, 1e-6,
				"the throughput is of the bytes sent, the %d stored, not the %d archived", stored, archived)
		})
	}
}
