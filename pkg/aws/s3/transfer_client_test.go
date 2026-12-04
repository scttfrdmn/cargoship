package s3

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// interruptedMPU is a transfermanager S3 client whose first UploadPart cancels
// the upload's context, as an interrupt does, and which records the context
// AbortMultipartUpload is called with.
type interruptedMPU struct {
	transfermanager.S3APIClient // nil: a call to anything else panics
	cancel                      context.CancelFunc

	mu       sync.Mutex
	aborts   int
	abortErr error // ctx.Err() of the AbortMultipartUpload call
}

func (c *interruptedMPU) CreateMultipartUpload(context.Context, *s3.CreateMultipartUploadInput, ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	return &s3.CreateMultipartUploadOutput{UploadId: aws.String("mpu-1")}, nil
}

func (c *interruptedMPU) UploadPart(ctx context.Context, _ *s3.UploadPartInput, _ ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	c.cancel()
	<-ctx.Done()
	return nil, ctx.Err()
}

func (c *interruptedMPU) AbortMultipartUpload(ctx context.Context, _ *s3.AbortMultipartUploadInput, _ ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.aborts++
	c.abortErr = ctx.Err()
	return &s3.AbortMultipartUploadOutput{}, ctx.Err()
}

// TestNewTransferClient_AbortsOnFreshContext pins #1437: a multipart upload
// that fails because its context was cancelled is aborted on a context the
// cancellation didn't reach. On the cancelled one the abort never reached S3,
// and the upload stayed open with its parts billed.
func TestNewTransferClient_AbortsOnFreshContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := &interruptedMPU{cancel: cancel}
	tm := NewTransferClient(fake, func(o *transfermanager.Options) {
		o.PartSizeBytes = 5 << 20
		o.Concurrency = 1
	})

	_, err := tm.UploadObject(ctx, &transfermanager.UploadObjectInput{
		Bucket: aws.String("b"), Key: aws.String("k"),
		Body: bytes.NewReader(make([]byte, 20<<20)), // over the 16 MiB multipart threshold
	})
	if err == nil {
		t.Fatal("UploadObject succeeded; the interrupted upload must fail")
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.aborts != 1 {
		t.Fatalf("AbortMultipartUpload called %d times, want 1", fake.aborts)
	}
	if fake.abortErr != nil {
		t.Fatalf("AbortMultipartUpload ran on a context that was already done (%v): the abort never reaches S3", fake.abortErr)
	}
}

// TestTransferClients_AllBuiltByNewTransferClient keeps #1437 fixed: a
// transfermanager client built directly aborts a failed multipart upload on the
// caller's context, which an interrupt has cancelled.
func TestTransferClients_AllBuiltByNewTransferClient(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found from %s: %v", root, err)
	}
	self, err := filepath.Abs("transfer_client.go")
	if err != nil {
		t.Fatal(err)
	}
	var offenders []string
	for _, dir := range []string{"cmd", "pkg", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			if abs, _ := filepath.Abs(path); abs == self {
				return nil
			}
			src, err := os.ReadFile(path) // #nosec G304 -- a source file of this module
			if err != nil {
				return err
			}
			if bytes.Contains(src, []byte("transfermanager.New(")) {
				offenders = append(offenders, path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(offenders) > 0 {
		t.Fatalf("build transfermanager clients with NewTransferClient, which sets FailTimeout (#1437): %v", offenders)
	}
}
