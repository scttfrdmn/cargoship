package cmd

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// headStoredObject is HeadObject of the object at key or, when it misses
// there, at the first of alts that holds it (manifest.ObjectKeys.Alternates,
// manifest.ReadAtAlternates), where restore reads it (#1637).
func headStoredObject(ctx context.Context, c objectHeader, bucket, key string, alts []string) (*s3.HeadObjectOutput, error) {
	out, _, err := manifest.ReadAtAlternates(key, alts, func(k string) (*s3.HeadObjectOutput, error) {
		return c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
	})
	return out, err
}
