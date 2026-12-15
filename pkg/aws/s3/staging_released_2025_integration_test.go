//go:build integration

package s3

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestUploadWithStaging_ReleasesEachStagedPart pins #2025's second half
// through the transporter. Each part over the content analysis's 10 MiB is
// staged, a copy of its bytes past them held by the stager, and nothing
// released one: the stager kept it under an ID of its own, which no release
// could name, until its ten-minute expiry, so an upload held a copy of most
// of every part for that long. Each is now released once its part is
// uploaded and its staging is done, whichever comes last.
func TestUploadWithStaging_ReleasesEachStagedPart(t *testing.T) {
	const partSize = 16 << 20
	data := archiveBytes2020(2*partSize + 8<<20)
	base := createSubstrateS3Client(t)
	bucket := "cargoship-test-2025-released"
	createSubstrateTestBucket(t, base, bucket)

	ctx := context.Background()
	st, err := NewStagingTransporter(ctx, base, awsconfig.S3Config{
		Bucket:             bucket,
		StorageClass:       awsconfig.StorageClassStandard,
		MultipartChunkSize: partSize,
		Concurrency:        4,
	}, &StagingConfig{EnableStaging: true, StageAheadChunks: 3, MaxStagingMemoryMB: 64}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Stop() })

	const key = "archives/released.tar.zst"
	_, err = st.UploadWithStaging(ctx, Archive{Key: key, Reader: bytes.NewReader(data), Size: int64(len(data))})
	require.NoError(t, err)
	assertStored2020(t, base, bucket, key, data)

	assert.Eventually(t, func() bool { return st.GetStagingMetrics().ActiveChunks == 0 }, 20*time.Second, 20*time.Millisecond,
		"the stager holds none of the upload's parts once it ends")
	assert.Zero(t, st.GetStagingMetrics().ActiveChunks, "the parts the stager holds")
}
