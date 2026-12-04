package s3

import (
	"bytes"
	"context"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// recordingS3 is a transfermanager S3 client that accepts every upload and
// counts single PUTs and multipart uploads.
type recordingS3 struct {
	transfermanager.S3APIClient // nil: a call to anything else panics

	mu         sync.Mutex
	puts, mpus int
}

func (c *recordingS3) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.puts++
	return &s3.PutObjectOutput{ETag: aws.String(`"e"`)}, nil
}

func (c *recordingS3) CreateMultipartUpload(context.Context, *s3.CreateMultipartUploadInput, ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mpus++
	return &s3.CreateMultipartUploadOutput{UploadId: aws.String("mpu-1")}, nil
}

func (c *recordingS3) UploadPart(context.Context, *s3.UploadPartInput, ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	return &s3.UploadPartOutput{ETag: aws.String(`"p"`)}, nil
}

func (c *recordingS3) CompleteMultipartUpload(context.Context, *s3.CompleteMultipartUploadInput, ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	return &s3.CompleteMultipartUploadOutput{ETag: aws.String(`"e-2"`)}, nil
}

// TestTransferOptions_MultipartThreshold pins #1493: S3Config.MultipartThreshold
// was validated (5 MB-5 GB) and then read by nothing, so every upload switched
// to multipart at transfermanager's 16 MiB default whatever it said. An object
// at or over the threshold is a multipart upload, and one under it is a single
// PUT; 0 keeps the SDK default.
func TestTransferOptions_MultipartThreshold(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name      string
		threshold int64
		size      int
		wantMPU   bool
	}{
		{"10 MiB object, 8 MiB threshold", 8 * mib, 10 * mib, true},
		{"20 MiB object, 64 MiB threshold", 64 * mib, 20 * mib, false},
		{"20 MiB object, default threshold", 0, 20 * mib, true},
		{"10 MiB object, default threshold", 0, 10 * mib, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &recordingS3{}
			cfg := awsconfig.S3Config{Bucket: "b", MultipartThreshold: tc.threshold, MultipartChunkSize: 5 * mib, Concurrency: 1}
			tm := NewTransferClient(fake, transferOptions(cfg))
			_, err := tm.UploadObject(context.Background(), &transfermanager.UploadObjectInput{
				Bucket: aws.String("b"), Key: aws.String("k"), Body: bytes.NewReader(make([]byte, tc.size)),
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := fake.mpus == 1; got != tc.wantMPU || fake.puts+fake.mpus != 1 {
				t.Fatalf("puts=%d multipart=%d, want multipart=%v", fake.puts, fake.mpus, tc.wantMPU)
			}
		})
	}
}
