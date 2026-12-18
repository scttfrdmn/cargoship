//go:build integration

package s3

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestUploadWithStaging_StoppedMidUploadLogsAtInfo pins a nit of #2510's
// round-2 review. Stop marks the transporter stopped, then stops its
// stager, so a part that read the mark before the one and asked the stager
// after the other is refused. Such an upload logged a WARN for the Stop its
// caller asked for, and its parts were only those offered before Stop:
// "parts=1 refused=1 shut_down=1" of an upload of 4. Once stopped, the
// stager's stopping is routine, and parts counts each part of the upload.
// The test takes Stop's steps apart, to put a part between them.
func TestUploadWithStaging_StoppedMidUploadLogsAtInfo(t *testing.T) {
	const partSize = 5 << 20
	const key = "archives/stopped.tar.zst"
	data := archiveBytes2020(4 * partSize)

	base := createSubstrateS3Client(t)
	bucket := "cargoship-test-2510-stop"
	createSubstrateTestBucket(t, base, bucket)

	// Parts 1 and 2 wait in UploadPart until the test lets each go.
	arrived := make(chan int32, 2)
	proceed := map[int32]chan struct{}{1: make(chan struct{}), 2: make(chan struct{})}
	release := map[int32]func(){
		1: sync.OnceFunc(func() { close(proceed[1]) }),
		2: sync.OnceFunc(func() { close(proceed[2]) }),
	}
	hold := middleware.InitializeMiddlewareFunc("hold2510stop", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if up, ok := in.Parameters.(*s3.UploadPartInput); ok {
			if n := aws.ToInt32(up.PartNumber); proceed[n] != nil {
				arrived <- n
				select {
				case <-proceed[n]:
				case <-ctx.Done():
					return middleware.InitializeOutput{}, middleware.Metadata{}, ctx.Err()
				}
			}
		}
		return next.HandleInitialize(ctx, in)
	})
	client := s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(hold, middleware.After)
		})
	})

	var logs syncBuffer
	ctx := context.Background()
	st, err := NewStagingTransporter(ctx, client, awsconfig.S3Config{
		Bucket:             bucket,
		StorageClass:       awsconfig.StorageClassStandard,
		MultipartChunkSize: partSize,
		Concurrency:        4,
	}, &StagingConfig{EnableStaging: true, MaxStagingMemoryMB: 64}, slog.New(slog.NewTextHandler(&logs, nil)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Stop() })
	t.Cleanup(release[1])
	t.Cleanup(release[2])

	errs := make(chan error, 1)
	go func() {
		_, err := st.UploadWithStaging(ctx, Archive{Key: key, Reader: bytes.NewReader(data), Size: int64(len(data))})
		errs <- err
	}()
	reach := func(want int32) {
		t.Helper()
		select {
		case n := <-arrived:
			require.Equal(t, want, n)
		case <-time.After(time.Minute):
			t.Fatalf("part %d didn't reach UploadPart", want)
		}
	}

	reach(1) // staged, and uploading
	require.NoError(t, st.stagingSystem.Stop())
	release[1]()
	reach(2) // refused by the stopped stager
	st.stopped.Store(true)
	release[2]()
	require.NoError(t, <-errs, "a part the stager refuses is uploaded directly")

	out := logs.String()
	var summaries []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "staging refused parts") {
			summaries = append(summaries, line)
		}
	}
	require.Len(t, summaries, 1, "one line for the upload:\n%s", out)
	assert.Contains(t, summaries[0], "level=INFO", "the caller asked for the Stop")
	assert.Contains(t, summaries[0], "parts=4", "each part of the upload")
	assert.Contains(t, summaries[0], "refused=1")
	assert.Contains(t, summaries[0], "stager_inactive=1")
}
