//go:build integration

package s3

import (
	"bytes"
	"context"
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

// TestUploadWithStaging_TwoUploadsOfOneKeyStageTheirOwnParts pins #2449's
// fourth item. A transporter's uploads share its stager, and a part's staged
// chunk was named by the archive's key and the part's number alone. So two
// uploads of one key staged their parts under the same names. The second
// upload's chunk replaced the first's, and the first upload's release then
// released the second's. Each part is now named by its multipart upload too.
func TestUploadWithStaging_TwoUploadsOfOneKeyStageTheirOwnParts(t *testing.T) {
	// #2439: a part of 10 MiB or less is staged now, so the parts are S3's
	// smallest. The stager's worker reads and analyzes each byte of a part,
	// and a part as large as another it holds is compared with it byte by
	// byte: under -race a 16 MiB part took about 17 s, and one compared with
	// it about 36 s, over the 10 s this waited (the review of #2478).
	const partSize = 5 << 20
	// #2477: the data is made before the transporter starts. Under the race
	// detector its loop is slow, and its stager's 5 s memory sample, which
	// staging was refused on then, came in the middle of the uploads.
	const key = "archives/twice.tar.zst"
	first := archiveBytes2020(partSize + 4<<20)
	second := bytes.Clone(first)
	for i := range second {
		second[i] ^= 0x5a // bytes of its own, so its part is no duplicate of the first's
	}

	base := createSubstrateS3Client(t)
	bucket := "cargoship-test-2449-streams"
	createSubstrateTestBucket(t, base, bucket)

	// Each upload's first part waits in UploadPart until both uploads have
	// staged theirs: until then, neither releases its staged chunk.
	arrived := make(chan struct{}, 2)
	proceed := make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	hold := middleware.InitializeMiddlewareFunc("hold2449", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if up, ok := in.Parameters.(*s3.UploadPartInput); ok && aws.ToInt32(up.PartNumber) == 1 {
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

	// A 16 MiB cap: the transporter uploads an archive under a quarter of
	// it without staging, and both uploads' first parts, 10 MiB, are under it.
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

	errs := make(chan error, 2)
	for _, data := range [][]byte{first, second} {
		go func() {
			_, err := st.UploadWithStaging(ctx, Archive{Key: key, Reader: bytes.NewReader(data), Size: int64(len(data))})
			errs <- err
		}()
	}
	for range 2 {
		select {
		case <-arrived:
		case <-time.After(30 * time.Second):
			t.Fatal("an upload didn't reach its first part")
		}
	}

	assert.Eventually(t, func() bool { return st.GetStagingMetrics().ActiveChunks == 2 }, time.Minute, 20*time.Millisecond,
		"each upload's first part is staged under a name of its own")
	assert.Equal(t, 2, st.GetStagingMetrics().ActiveChunks, "the parts the stager holds")

	release()
	for range 2 {
		require.NoError(t, <-errs)
	}
	assert.Eventually(t, func() bool { return st.GetStagingMetrics().ActiveChunks == 0 }, time.Minute, 20*time.Millisecond,
		"the stager holds none of either upload's parts once both end")
}
