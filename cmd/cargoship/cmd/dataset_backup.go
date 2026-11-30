package cmd

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// setBackupSSE gives in, prune's CopyObject of manifest m (stored at key) to
// its .pre-compact.bak, the manifest's encryption (#1086). A copy without SSE
// fields gets the bucket default, not the source's, so the backup of a
// manifest stored SSE-KMS under the upload's --kms-key-id landed under SSE-S3.
// It uses the upload's data key when m records one, as the manifest itself is
// written (#1016), else the source object's own KMS key; a manifest with
// neither keeps the bucket default.
func setBackupSSE(ctx context.Context, s3Client *s3.Client, bucket, key string, m *manifest.Manifest, in *s3.CopyObjectInput) error {
	if m.Encryption != nil && m.Encryption.DataKMSKeyID != "" {
		in.ServerSideEncryption = types.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(m.Encryption.DataKMSKeyID)
		return nil
	}
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return fmt.Errorf("read the manifest's encryption before backing it up: %w", err)
	}
	switch head.ServerSideEncryption {
	case types.ServerSideEncryptionAwsKms, types.ServerSideEncryptionAwsKmsDsse:
		in.ServerSideEncryption = head.ServerSideEncryption
		in.SSEKMSKeyId = head.SSEKMSKeyId
		in.BucketKeyEnabled = head.BucketKeyEnabled
	}
	return nil
}
