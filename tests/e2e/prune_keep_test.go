//go:build e2e

// Object helpers. #1021's regression, TestPrune_KeepsAKeptVersionsFileAtAPrunedManifestKey,
// was here: a direct upload before #1020 stored a root-level manifest.json at
// uploads/<id>/manifest.json, the key prune deletes as the pruned version's
// uncompressed manifest. Only a release before v0.58.0 wrote that layout, so
// since the format floor (#3166) no upload this build reads has it, and the
// file at that key reads as a manifest such a release wrote. The layout's
// code goes with #3168.
package e2e

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// headObject fails the test unless key exists in bucket.
func headObject(t *testing.T, bucket, key string) {
	t.Helper()
	if !objectExists(t, bucket, key) {
		t.Fatalf("expected object s3://%s/%s to exist", bucket, key)
	}
}

// objectExists reports whether key exists in bucket.
func objectExists(t *testing.T, bucket, key string) bool {
	t.Helper()
	_, err := fixtureS3Client().HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	return err == nil
}
