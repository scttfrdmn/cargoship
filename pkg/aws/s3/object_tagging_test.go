package s3

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
)

// TestTransporters_ApplyArchiveTagging pins #1077 for every request a
// transporter builds: Archive.Tagging becomes x-amz-tagging on the single
// PutObject (basic and optimized transporters) and on the staged
// CreateMultipartUpload, so a chunk carries the tag the lifecycle templates
// select on. An archive without Tagging (a caller that isn't writing a chunk)
// is written untagged.
func TestTransporters_ApplyArchiveTagging(t *testing.T) {
	cfg := awsconfig.S3Config{Bucket: "b"}
	basic := &Transporter{config: cfg}
	optimized := &OptimizedTransporter{config: cfg}
	staged := &StagingTransporter{Transporter: basic}

	for _, tc := range []struct {
		name    string
		tagging string
		want    *string
	}{
		{"chunk", lifecycle.ChunkTagging, aws.String(lifecycle.ChunkTagging)},
		{"untagged", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := Archive{Key: "p/uploads/u/shard-0/chunk-0.tar.zst", Tagging: tc.tagging}
			assert.Equal(t, tc.want, basic.putObjectInput(a, types.StorageClassStandard).Tagging, "basic transporter")
			assert.Equal(t, tc.want, optimized.putObjectInput(&a).Tagging, "optimized transporter")
			assert.Equal(t, tc.want, staged.createMultipartUploadInput(a, types.StorageClassStandard).Tagging, "staged multipart upload")
		})
	}
}

// TestStagingTransporter_CreateMultipartUploadInput keeps the fields the
// extracted builder took over from uploadLargeFileWithStaging.
func TestStagingTransporter_CreateMultipartUploadInput(t *testing.T) {
	st := &StagingTransporter{Transporter: &Transporter{config: awsconfig.S3Config{Bucket: "b", KMSKeyID: "k"}}}
	in := st.createMultipartUploadInput(Archive{Key: "x", CompressionType: "zstd"}, types.StorageClassGlacier)
	assert.Equal(t, "b", aws.ToString(in.Bucket))
	assert.Equal(t, "x", aws.ToString(in.Key))
	assert.Equal(t, types.StorageClassGlacier, in.StorageClass)
	assert.Equal(t, types.ServerSideEncryptionAwsKms, in.ServerSideEncryption)
	assert.Equal(t, "k", aws.ToString(in.SSEKMSKeyId))
	assert.Equal(t, "zstd", in.Metadata["cargoship-compression-type"])
}
