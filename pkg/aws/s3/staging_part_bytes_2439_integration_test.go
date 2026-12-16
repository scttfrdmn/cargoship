//go:build integration

package s3

import (
	"bytes"
	"context"
	"fmt"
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

// TestUploadWithStaging_StagesEachPartWhole pins #2439 through the
// transporter. The stager's boundary prediction read the part's reader past
// 10 MiB, and the chunk was staged from what was left, so a part of 10 MiB
// or less wasn't staged, and a larger one's chunk lost its first 10 MiB or
// so. Each part's staged chunk now holds the part's bytes.
func TestUploadWithStaging_StagesEachPartWhole(t *testing.T) {
	for _, partSize := range []int64{5 << 20, 16 << 20} {
		t.Run(fmt.Sprintf("%d MiB parts", partSize>>20), func(t *testing.T) {
			// The review of #2478, N2: the data is made before the
			// transporter starts, as the #2449 test's is (#2477), so its
			// making isn't in the middle of the stager's work.
			const key = "archives/whole.tar.zst"
			data := archiveBytes2020(int(partSize) + 3<<20 + 7)

			base := createSubstrateS3Client(t)
			bucket := fmt.Sprintf("cargoship-test-2439-%d", partSize>>20)
			createSubstrateTestBucket(t, base, bucket)

			// The first part waits in UploadPart, so its staged chunk isn't
			// released while the test reads it.
			arrived := make(chan string, 1)
			proceed := make(chan struct{})
			release := sync.OnceFunc(func() { close(proceed) })
			hold := middleware.InitializeMiddlewareFunc("hold2439", func(ctx context.Context, in middleware.InitializeInput,
				next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
				if up, ok := in.Parameters.(*s3.UploadPartInput); ok && aws.ToInt32(up.PartNumber) == 1 {
					arrived <- aws.ToString(up.UploadId)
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

			ctx := context.Background()
			st, err := NewStagingTransporter(ctx, client, awsconfig.S3Config{
				Bucket:             bucket,
				StorageClass:       awsconfig.StorageClassStandard,
				MultipartChunkSize: partSize,
				Concurrency:        4,
			}, &StagingConfig{EnableStaging: true, StageAheadChunks: 3, MaxStagingMemoryMB: 16}, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = st.Stop() })
			t.Cleanup(release)

			errs := make(chan error, 1)
			go func() {
				_, err := st.UploadWithStaging(ctx, Archive{Key: key, Reader: bytes.NewReader(data), Size: int64(len(data))})
				errs <- err
			}()
			var uploadID string
			select {
			case uploadID = <-arrived:
			case <-time.After(30 * time.Second):
				t.Fatal("the upload didn't reach its first part")
			}

			// The worker reads and analyzes each byte of the part: under
			// -race a 16 MiB part took about 17 s.
			stream := uploadID + "/" + key + "-part-1"
			assert.Eventually(t, func() bool {
				_, err := st.stagingSystem.GetStagedChunk(stream)
				return err == nil
			}, time.Minute, 20*time.Millisecond, "the first part is staged")
			if chunk, err := st.stagingSystem.GetStagedChunk(stream); assert.NoError(t, err) {
				want := data[:partSize]
				assert.Equal(t, len(want), len(chunk.Data), "the staged chunk holds each byte of the part")
				assert.True(t, bytes.Equal(want, chunk.Data), "and they are the part's")
			}

			release()
			require.NoError(t, <-errs)
			assertStored2020(t, base, bucket, key, data)
		})
	}
}
