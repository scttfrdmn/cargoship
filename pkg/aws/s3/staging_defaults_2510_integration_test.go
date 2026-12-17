//go:build integration

package s3

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestUploadWithStaging_StagesWithAnUnsetDepthOrConcurrency pins I1 of
// #2510's review. The stager's queue holds StageAheadChunks*2 requests, and
// it runs a worker for each of the transporter's Concurrency. A 0 in either,
// as a field left unset is, was taken as it was. With a queue of none, each
// part was refused queue_full. With no worker, the parts queued were never
// staged, and their buffers were held until Stop. Each 0 takes a default
// now, as the basic path's transfermanager takes 5 for a Concurrency of 0.
func TestUploadWithStaging_StagesWithAnUnsetDepthOrConcurrency(t *testing.T) {
	const partSize = 5 << 20
	data := archiveBytes2020(4 * partSize) // over the 16 MiB a 64 MiB cap stages from

	base := createSubstrateS3Client(t)
	bucket := "cargoship-test-2510-defaults"
	createSubstrateTestBucket(t, base, bucket)

	for _, tt := range []struct {
		name                    string
		stageAhead, concurrency int
	}{
		{"no depth", 0, 4},
		{"no concurrency", 3, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs syncBuffer
			ctx := context.Background()
			st, err := NewStagingTransporter(ctx, base, awsconfig.S3Config{
				Bucket:             bucket,
				StorageClass:       awsconfig.StorageClassStandard,
				MultipartChunkSize: partSize,
				Concurrency:        tt.concurrency,
			}, &StagingConfig{EnableStaging: true, StageAheadChunks: tt.stageAhead, MaxStagingMemoryMB: 64},
				slog.New(slog.NewTextHandler(&logs, nil)))
			require.NoError(t, err)
			t.Cleanup(func() { _ = st.Stop() })

			key := "archives/" + strings.ReplaceAll(tt.name, " ", "-") + ".tar.zst"
			_, err = st.UploadWithStaging(ctx, Archive{Key: key, Reader: bytes.NewReader(data), Size: int64(len(data))})
			require.NoError(t, err)
			out := logs.String()
			assert.NotContains(t, out, "staging refused parts", "four parts, a queue of six and a cap of 64 MiB refuse none:\n%s", out)
			assert.Eventually(t, func() bool { return st.GetStagingMetrics().StagingQueueLength == 0 },
				30*time.Second, 50*time.Millisecond, "a worker takes each part queued")
		})
	}
}

// TestUploadWithStaging_ReusedAfterStopLogsNoRefusals pins N6 of #2510's
// review. A pipeline's Run closes its transporter, which still uploads
// after that (NewPipelineTransporter). But its stopped stager refused each
// part stager_inactive, so each archive logged a WARN. Once stopped, the
// transporter uploads each part directly, without asking its stager.
func TestUploadWithStaging_ReusedAfterStopLogsNoRefusals(t *testing.T) {
	const partSize = 5 << 20
	data := archiveBytes2020(4 * partSize)

	base := createSubstrateS3Client(t)
	bucket := "cargoship-test-2510-reused"
	createSubstrateTestBucket(t, base, bucket)

	var logs syncBuffer
	ctx := context.Background()
	st, err := NewStagingTransporter(ctx, base, awsconfig.S3Config{
		Bucket:             bucket,
		StorageClass:       awsconfig.StorageClassStandard,
		MultipartChunkSize: partSize,
		Concurrency:        4,
	}, &StagingConfig{EnableStaging: true, StageAheadChunks: 3, MaxStagingMemoryMB: 64},
		slog.New(slog.NewTextHandler(&logs, nil)))
	require.NoError(t, err)
	require.NoError(t, st.Stop())

	const key = "archives/reused.tar.zst"
	_, err = st.UploadWithStaging(ctx, Archive{Key: key, Reader: bytes.NewReader(data), Size: int64(len(data))})
	require.NoError(t, err)
	out := logs.String()
	assert.NotContains(t, out, "staging refused parts", "a stopped stager isn't asked:\n%s", out)

	head, err := base.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err)
	assert.Equal(t, int64(len(data)), aws.ToInt64(head.ContentLength))
}
