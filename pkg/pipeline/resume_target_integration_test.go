//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestResume_RefusesAnotherTargetsUpload pins #1435 in the pipeline: a resume
// loads the upload's partial manifest and adds the files it scans, but never
// compared the source, bucket and prefix the partial manifest records with its
// own. Resuming another directory's upload finished it with this directory's
// files. Put, Get, Head and Delete only.
func TestResume_RefusesAnotherTargetsUpload(t *testing.T) {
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
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = substrateURL != "" })

	src := t.TempDir()
	writePrefixedFiles(t, src, "r", 3, 1024)
	other := t.TempDir()
	writePrefixedFiles(t, other, "o", 3, 1024)
	prefix := fmt.Sprintf("resume-target-%d", time.Now().UnixNano())

	// savePartial stores the partial manifest of an interrupted upload of
	// source to recBucket/recPrefix, under prefix in bucket.
	savePartial := func(t *testing.T, id, source, recBucket, recPrefix string) {
		t.Helper()
		b, err := manifest.NewBuilder(id, filepath.ToSlash(source), recBucket, recPrefix, region)
		require.NoError(t, err)
		data, err := b.Build().ToJSONCompressed()
		require.NoError(t, err)
		key := manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ)
		_, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(data)})
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = client.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		})
	}
	resumeConfig := func(id string) *PipelineConfig {
		return &PipelineConfig{
			ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
			S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
			UseRealS3: true, S3Client: client,
			EnableManifest: true, EnablePartialManifest: true,
			SourcePath: src, ResumeMode: true, ResumeUploadID: id,
		}
	}

	for _, tc := range []struct {
		name, source, bucket, prefix, want string
	}{
		{name: "another source", source: other, bucket: bucket, prefix: prefix, want: filepath.ToSlash(other)},
		{name: "another bucket", source: src, bucket: "some-other-bucket", prefix: prefix, want: "some-other-bucket"},
		{name: "another prefix", source: src, bucket: bucket, prefix: "elsewhere", want: "elsewhere"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("u-%d", time.Now().UnixNano())
			savePartial(t, id, tc.source, tc.bucket, tc.prefix)
			_, err := NewPipeline(resumeConfig(id))
			require.Error(t, err, "a resume must refuse the partial manifest of an upload of %s to %s/%s", tc.source, tc.bucket, tc.prefix)
			assert.Contains(t, err.Error(), "refusing to resume")
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	t.Run("same source and destination, scanning another directory", func(t *testing.T) {
		id := fmt.Sprintf("u-%d", time.Now().UnixNano())
		// #3167: the prefix as a release since v0.58.0 records it. One
		// recorded with its slash, "p/", keys the upload's objects under
		// p//uploads/, where no release since reads, so its resume is refused
		// (TestRefuseOtherTarget_ANonCanonicalPrefix).
		savePartial(t, id, src, bucket, prefix)
		p, err := NewPipeline(resumeConfig(id))
		require.NoError(t, err)
		_, err = runClosed(ctx, p, other)
		require.Error(t, err, "Run must scan the source the resumed upload records")
		assert.Contains(t, err.Error(), "refusing to resume")
	})
}
