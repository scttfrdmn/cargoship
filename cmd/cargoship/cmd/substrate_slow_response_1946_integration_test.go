//go:build integration

package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	substrate "github.com/scttfrdmn/substrate/emulator"
)

// TestLaunchSubstrate_ASlowCompleteKeepsItsResponse pins #1946. Under load,
// TestIntegration_DataIntegrity_BasicRoundTrip/tar.bz2_format failed with
// NoSuchUpload on CompleteMultipartUpload. Substrate's default server config
// gives a response 30 seconds from the request (WriteTimeout). Its Complete
// of a large object assembles every part, and when that took longer, the
// upload was completed but the response was cut off. The SDK retried the
// request, as a connection error, and the retry found no upload. The
// package's emulator sets no such limit, as S3 sets none on a Complete,
// which can take minutes. One Complete is held past Substrate's default
// write timeout here, and the upload must succeed.
func TestLaunchSubstrate_ASlowCompleteKeepsItsResponse(t *testing.T) {
	def, err := time.ParseDuration(substrate.DefaultConfig().Server.WriteTimeout)
	require.NoError(t, err)
	require.Positive(t, def, "Substrate's default write timeout")
	fault := substrate.NewFaultController(substrate.FaultConfig{Enabled: true, Rules: []substrate.FaultRule{{
		Service: "s3", Operation: "CompleteMultipartUpload", FaultType: "latency",
		LatencyMs: int((def + 2*time.Second).Milliseconds()), Times: 1,
	}}}, 1946)
	url, cancel, err := launchSubstrate(substrate.ServerOptions{Fault: fault})
	require.NoError(t, err)
	t.Cleanup(cancel)

	ctx := context.Background()
	client := s3.NewFromConfig(aws.Config{
		Region: "us-east-1", BaseEndpoint: aws.String(url),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	}, func(o *s3.Options) { o.UsePathStyle = true })
	const bucket, key = "slow-complete-1946", "test-archives/archive.tar.bz2"
	_, err = client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	require.NoError(t, err)

	// Above transfermanager's 16 MiB multipart threshold: three parts.
	body := bytes.Repeat([]byte("cargoship-test 1946\n"), 1<<20)
	_, err = transfermanager.New(client).UploadObject(ctx, &transfermanager.UploadObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(body),
	})
	require.NoError(t, err, "the Complete's response was cut off, and its retry found no upload")
	assert.Equal(t, 1, fault.FaultsFired(), "the Complete was held past the default write timeout")
	head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err)
	assert.Equal(t, int64(len(body)), aws.ToInt64(head.ContentLength))
}
