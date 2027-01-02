//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_SaysTheStateAndS3DisagreeOnAStrayEncryptedPartial pins the
// #2403 review's round-2 item 2. An encrypted partial manifest stored beside
// a plaintext upload's partial, or in place of it, by anyone who may write to
// the bucket, refused every resume of the upload for having been started with
// --encrypt-manifest, though its local resume state records that it wasn't,
// and said to resume it with the same KMS settings, which refused too. It is
// still refused: the refusal now says the state and S3 disagree, and that
// deleting the stray object gets past it.
func TestResume_SaysTheStateAndS3DisagreeOnAStrayEncryptedPartial(t *testing.T) {
	if substrateURL == "" {
		t.Skip("needs the emulator")
	}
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
	pathStyle := func(o *s3.Options) { o.UsePathStyle = substrateURL != "" }
	plain := s3.NewFromConfig(cfg, pathStyle)
	plaintext := func(pc *PipelineConfig) *PipelineConfig {
		pc.KMSKeyID, pc.EncryptManifest, pc.KMSClient = "", false, nil
		return pc
	}

	for _, beside := range []bool{true, false} {
		t.Run(fmt.Sprintf("beside its plaintext partial %t", beside), func(t *testing.T) {
			src := t.TempDir()
			writeRandomFiles(t, src, "f-", 200, 30*1024)
			prefix := fmt.Sprintf("resume-stray-sealed-2403-%d", time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
			flaky := s3.NewFromConfig(cfg, pathStyle, func(o *s3.Options) {
				o.HTTPClient = &http.Client{Transport: &failOneChunk{next: http.DefaultTransport}}
			})
			p, err := NewPipeline(plaintext(resumeConfig2364(bucket, prefix, region, uploadID, src, flaky, nil, "", false)))
			require.NoError(t, err)
			r, err := runClosed(ctx, p, src)
			require.NoError(t, err)
			require.False(t, r.Success)
			st, err := resume.LoadState(uploadID)
			require.NoError(t, err, "the interrupted run saved its local resume state")
			require.False(t, st.EncryptManifest)
			_, err = manifest.DownloadPartialManifestFromS3(ctx, plain, bucket, prefix, uploadID)
			require.NoError(t, err, "the interrupted run saved its plaintext partial manifest")
			if !beside {
				_, err = plain.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket),
					Key: aws.String(manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ))})
				require.NoError(t, err)
			}
			stray := manifest.UploadKey(prefix, uploadID, manifest.PartialEncryptedManifestFileNameGZ)
			_, err = plain.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(stray),
				Body: strings.NewReader("not a manifest")})
			require.NoError(t, err)

			p, err = NewPipeline(plaintext(resumeConfig2364(bucket, prefix, region, uploadID, src, plain, nil, "", true)))
			if err == nil {
				r, err = runClosed(ctx, p, src)
				if err == nil && !r.Success {
					err = fmt.Errorf("resume failed: %v", r.Errors)
				}
			}
			require.Error(t, err, "a resume beside an encrypted partial manifest is refused")
			assert.ErrorContains(t, err, "disagree")
			assert.ErrorContains(t, err, "s3://"+bucket+"/"+stray, "the refusal names the stray object")
			assert.NotContains(t, err.Error(), "was started with --encrypt-manifest", "the local state records it wasn't")
		})
	}
}
