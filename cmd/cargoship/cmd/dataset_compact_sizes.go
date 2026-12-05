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
// A chunk is read where restore reads it, at its key or another (#1637).
func recordRealChunkSizes(ctx context.Context, s3Client *s3.Client, bucket, prefix string, m *manifest.Manifest) error {
	for _, i := range manifest.ChunksWithUntrustedSize(m) {
		c := &m.Chunks[i]
		key := manifest.ResolveObjectKey(prefix, bucket, c.S3Key)
		head, err := headStoredObject(ctx, s3Client, bucket, key, manifest.AlternateObjectKeys(prefix, prefix, bucket, key))
		if err != nil {
			return fmt.Errorf("read the size of chunk %s, written before format 2.1: %w", key, err)
		}
		c.CompressedSize = aws.ToInt64(head.ContentLength)
	}
	return nil
}

// headStoredObject is HeadObject of the object at key or, when that is
// NotFound, at the first of alts that holds it (manifest.AlternateObjectKeys),
// where restore reads it (#1637). An error other than NotFound at one of alts
// is returned only when none holds the object; a miss at every key returns
// key's NotFound.
func headStoredObject(ctx context.Context, c objectHeader, bucket, key string, alts []string) (*s3.HeadObjectOutput, error) {
	out, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err == nil || !manifest.IsNotFound(err) {
		return out, err
	}
	var altErr error
	for _, alt := range alts {
		out, aerr := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(alt)})
		switch {
		case aerr == nil:
			return out, nil
		case altErr == nil && !manifest.IsNotFound(aerr):
			altErr = fmt.Errorf("at %s: %w", alt, aerr)
		}
	}
	if altErr != nil {
		return nil, altErr
	}
	return nil, err
}
