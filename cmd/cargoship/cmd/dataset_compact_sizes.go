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
// A chunk is read where restore reads it: its key resolved in the prefix and
// bucket m records, re-rooted at prefix, or another of its keys (#1637).
func recordRealChunkSizes(ctx context.Context, s3Client *s3.Client, bucket, prefix string, m *manifest.Manifest) error {
	for _, i := range manifest.ChunksWithUntrustedSize(m) {
		c := &m.Chunks[i]
		key := manifest.ResolveObjectKeyAt(m.Prefix, prefix, m.Bucket, c.S3Key)
		head, err := headStoredObject(ctx, s3Client, bucket, key, manifest.AlternateObjectKeys(m.Prefix, prefix, m.Bucket, key))
		if err != nil {
			return fmt.Errorf("read the size of chunk %s, written before format 2.1: %w", key, err)
		}
		c.CompressedSize = aws.ToInt64(head.ContentLength)
	}
	return nil
}

// headStoredObject is HeadObject of the object at key or, when it misses
// there, at the first of alts that holds it (manifest.AlternateObjectKeys,
// manifest.ReadAtAlternates), where restore reads it (#1637).
func headStoredObject(ctx context.Context, c objectHeader, bucket, key string, alts []string) (*s3.HeadObjectOutput, error) {
	out, _, err := manifest.ReadAtAlternates(key, alts, func(k string) (*s3.HeadObjectOutput, error) {
		return c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
	})
	return out, err
}
