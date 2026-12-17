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

// syncBuffer is a bytes.Buffer that the transporter's goroutines may log to
// at once.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestUploadWithStaging_LogsTheRefusalsOncePerUpload pins #2481's second
// half. A part the stager refuses is uploaded directly, and the transporter
// logged a WARN for each: with the cap full, as it is when other uploads'
// parts are staged and uploading, that was a line per part. An upload now
// logs its refusals once, when it ends, with how many parts and why, the
// upload's ID and the first refusal's error (#2510's review). Each part of
// this one was refused, but the holder's was staged, so the cap is full of
// load, and the line is at INFO (#2510's round-2 review).
func TestUploadWithStaging_LogsTheRefusalsOncePerUpload(t *testing.T) {
	const partSize = 16 << 20
	const holder, refused = "archives/holder.tar.zst", "archives/refused.tar.zst"
	// The data is made before the transporter starts (#2477).
	held := archiveBytes2020(partSize)
	data := archiveBytes2020(3 * partSize) // three whole parts, each over what the cap has left

	base := createSubstrateS3Client(t)
	bucket := "cargoship-test-2481-refusals"
	createSubstrateTestBucket(t, base, bucket)

	// The holder's part waits in UploadPart until the test lets it go, so
	// its staged chunk fills the 16 MiB cap while the other upload runs.
	arrived := make(chan struct{}, 1)
	proceed := make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	hold := middleware.InitializeMiddlewareFunc("hold2481", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if up, ok := in.Parameters.(*s3.UploadPartInput); ok && aws.ToString(up.Key) == holder {
			arrived <- struct{}{}
			select {
			case <-proceed:
			case <-ctx.Done():
				return middleware.InitializeOutput{}, middleware.Metadata{}, ctx.Err()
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
	}, &StagingConfig{EnableStaging: true, StageAheadChunks: 3, MaxStagingMemoryMB: 16},
		slog.New(slog.NewTextHandler(&logs, nil)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Stop() })
	t.Cleanup(release)

	errs := make(chan error, 1)
	go func() {
		_, err := st.UploadWithStaging(ctx, Archive{Key: holder, Reader: bytes.NewReader(held), Size: int64(len(held))})
		errs <- err
	}()
	select {
	case <-arrived:
	case <-time.After(time.Minute):
		t.Fatal("the holder didn't reach its part")
	}

	result, err := st.UploadWithStaging(ctx, Archive{Key: refused, Reader: bytes.NewReader(data), Size: int64(len(data))})
	require.NoError(t, err, "a part the stager refuses is uploaded directly")
	release()
	require.NoError(t, <-errs)

	out := logs.String()
	assert.Equal(t, 0, strings.Count(out, "staging failed, uploading directly"), "no line per part:\n%s", out)
	var summaries []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "staging refused parts") {
			summaries = append(summaries, line)
		}
	}
	require.Len(t, summaries, 1, "one line for the upload whose parts were refused:\n%s", out)
	assert.Contains(t, summaries[0], "key="+refused)
	assert.Contains(t, summaries[0], "refused=3")
	assert.Contains(t, summaries[0], "parts=3")
	assert.Contains(t, summaries[0], "buffer_full=3")
	assert.Contains(t, summaries[0], "level=INFO", "another upload's part holds the cap")
	assert.Contains(t, summaries[0], "upload_id="+result.UploadID)
	assert.Contains(t, summaries[0], "first_error=\"buffer_full: ")
	assert.Contains(t, summaries[0], "which were uploaded directly")
}
