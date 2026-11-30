package cmd

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// recordRealChunkSizes sets the CompressedSize of every chunk of the merged
// view m that was written before format 2.1 to its object's real size, read
// with HeadObject (#971). Those chunks record the pre-#445 uncompressed
// estimate, which only their writer's version marks as untrusted; compaction
// writes m in this build's format, whose sizes restore trusts, so the estimate
// (12 MiB for a 1.8 KB chunk) made restore reject the object as truncated. A
// chunk that can't be read stops the compaction before anything is rewritten.
func recordRealChunkSizes(ctx context.Context, s3Client *s3.Client, bucket, prefix string, m *manifest.Manifest) error {
	for _, i := range manifest.ChunksWithUntrustedSize(m) {
		c := &m.Chunks[i]
		key := manifest.ResolveObjectKey(prefix, bucket, c.S3Key)
		head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			return fmt.Errorf("read the size of chunk %s, written before format 2.1: %w", key, err)
		}
		c.CompressedSize = aws.ToInt64(head.ContentLength)
	}
	return nil
}
