//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSavePartialManifest_UsesTheDataKMSKey pins the pipeline half of #1016. The
// partial manifest lists every file stored so far, like the final one, but
// savePartialManifest sent no SSE fields, so under --kms-key-id it landed under
// the bucket default while the data and (since #1084) the final manifest used the
// CMK.
func TestSavePartialManifest_UsesTheDataKMSKey(t *testing.T) {
	if substrateURL == "" {
		t.Skip("needs the emulator: it uses a placeholder key ARN, which real AWS (the CI role) refuses")
	}
	const key = "arn:aws:kms:us-east-1:000000000000:key/cargoship-test"
	bucket := os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	src := t.TempDir()
	writeRandomFiles(t, src, "f", 3, 1024)
	pc := &PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: bucket, S3Prefix: fmt.Sprintf("partial-sse-%d", time.Now().UnixNano()), S3Region: region,
		UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
		EnableManifest: true, SourcePath: src, KMSKeyID: key,
	}
	p, err := NewPipeline(pc)
	require.NoError(t, err)
	// A partial manifest is only saved once a chunk is recorded.
	p.manifestBuilder.(*manifest.Builder).AddChunk(manifest.ChunkEntry{
		ID: 0, S3Key: pc.S3Prefix + "/uploads/x/shard-0/chunk-0.tar.zst", FileCount: 1, FilePaths: []string{"f00000.dat"},
	})
	require.NoError(t, p.savePartialManifest(ctx))

	found := 0
	for _, k := range p.partialManifestKeys() {
		head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
		if err != nil {
			continue // only one partial-manifest form is written
		}
		found++
		require.Equal(t, types.ServerSideEncryptionAwsKms, head.ServerSideEncryption, "%s must be SSE-KMS under --kms-key-id", k)
		require.Equal(t, key, aws.ToString(head.SSEKMSKeyId), "%s must use the data key", k)
	}
	require.Equal(t, 1, found, "savePartialManifest must have written a partial manifest")
}
