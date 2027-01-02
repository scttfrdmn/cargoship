package cmd

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// compactionSource returns the key of uploadID's compressed manifest, which
// compaction backs up before rewriting it, at the normalized location, where
// the rewrite goes too (UploadToS3, #1858 review round 5). It returns how S3 reports
// the manifest it found stored, too, by the HEAD that found it
// (manifest.StoredSSEOf): what the backup of a trusted compaction is judged by
// (pruneTrust.trustedSSE), so that a trusted run HEADs the manifest no more than
// v0.54.0 did (#2697 review, round 3, 2).
func compactionSource(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string) (string,
	manifest.StoredSSE, error) {
	base := manifest.UploadsPrefix(prefix)
	key := base + uploadID + "/" + manifest.ManifestFileNameGZ
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err == nil {
		return key, manifest.StoredSSEOf(head), nil
	}
	if !manifest.IsNotFound(err) {
		return "", manifest.StoredSSE{}, fmt.Errorf("find the manifest of %s to back up: %w", uploadID, err)
	}
	return "", manifest.StoredSSE{}, fmt.Errorf("no %s for %s under this prefix to back up before compacting",
		manifest.ManifestFileNameGZ, uploadID)
}
