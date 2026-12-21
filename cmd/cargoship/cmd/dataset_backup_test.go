package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// headOnlyS3 returns an S3 client whose every request gets status and headers
// from a local server, for exercising one HeadObject.
func headOnlyS3(t *testing.T, status int, headers map[string]string) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.RetryMaxAttempts = 1 })
}

// TestSetBackupSSE pins #1086: prune's .pre-compact.bak copy carries the
// manifest's SSE-KMS, from how the manifest was stored when prune read it
// (the #2638 review, round 3), or else the source object.
func TestSetBackupSSE(t *testing.T) {
	ctx := context.Background()
	const key = "arn:aws:kms:us-east-1:123456789012:key/test"

	for _, tc := range []struct {
		name string
		sse  manifest.StoredSSE
	}{
		{name: "the manifest's key, no lookup", sse: manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms,
			KMSKeyID: key}},
		// #2614 review: the algorithm and Bucket Key are the manifest's too.
		{name: "the manifest's dual-layer key, no lookup",
			sse: manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKmsDsse, KMSKeyID: key}},
		{name: "the manifest's key with a Bucket Key, no lookup",
			sse: manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: key, BucketKey: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &s3.CopyObjectInput{}
			if err := setBackupSSE(ctx, nil, "b", "k", tc.sse, in); err != nil {
				t.Fatal(err)
			}
			if in.ServerSideEncryption != tc.sse.Algorithm || aws.ToString(in.SSEKMSKeyId) != key ||
				aws.ToBool(in.BucketKeyEnabled) != tc.sse.BucketKey {
				t.Errorf("copy SSE = %q %q bucket-key %v, want %+v", in.ServerSideEncryption, aws.ToString(in.SSEKMSKeyId),
					aws.ToBool(in.BucketKeyEnabled), tc.sse)
			}
		})
	}

	t.Run("source object's KMS key", func(t *testing.T) {
		client := headOnlyS3(t, http.StatusOK, map[string]string{
			"x-amz-server-side-encryption":                    "aws:kms",
			"x-amz-server-side-encryption-aws-kms-key-id":     key,
			"x-amz-server-side-encryption-bucket-key-enabled": "true",
		})
		in := &s3.CopyObjectInput{}
		if err := setBackupSSE(ctx, client, "b", "k", manifest.StoredSSE{}, in); err != nil {
			t.Fatal(err)
		}
		if in.ServerSideEncryption != types.ServerSideEncryptionAwsKms || aws.ToString(in.SSEKMSKeyId) != key ||
			!aws.ToBool(in.BucketKeyEnabled) {
			t.Errorf("copy SSE = %q %q bucket-key %v, want the source's", in.ServerSideEncryption, aws.ToString(in.SSEKMSKeyId), aws.ToBool(in.BucketKeyEnabled))
		}
	})

	// The #2638 review, round 3: a manifest stored under SSE-S3 has its
	// backup stored so, not under the bucket default, which may be a KMS key.
	t.Run("the manifest's SSE-S3, no lookup", func(t *testing.T) {
		in := &s3.CopyObjectInput{SSEKMSKeyId: aws.String(key), BucketKeyEnabled: aws.Bool(true)}
		if err := setBackupSSE(ctx, nil, "b", "k", manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAes256}, in); err != nil {
			t.Fatal(err)
		}
		if in.ServerSideEncryption != types.ServerSideEncryptionAes256 || in.SSEKMSKeyId != nil || in.BucketKeyEnabled != nil {
			t.Errorf("copy SSE = %q %v bucket-key %v, want AES256 alone", in.ServerSideEncryption, in.SSEKMSKeyId,
				in.BucketKeyEnabled)
		}
	})

	t.Run("bucket default stays the default", func(t *testing.T) {
		client := headOnlyS3(t, http.StatusOK, map[string]string{"x-amz-server-side-encryption": "AES256"})
		in := &s3.CopyObjectInput{}
		if err := setBackupSSE(ctx, client, "b", "k", manifest.StoredSSE{}, in); err != nil {
			t.Fatal(err)
		}
		if in.ServerSideEncryption != "" || in.SSEKMSKeyId != nil {
			t.Errorf("copy SSE = %q %v, want none set (bucket default)", in.ServerSideEncryption, in.SSEKMSKeyId)
		}
	})

	t.Run("an unreadable source is an error", func(t *testing.T) {
		client := headOnlyS3(t, http.StatusForbidden, nil)
		if err := setBackupSSE(ctx, client, "b", "k", manifest.StoredSSE{}, &s3.CopyObjectInput{}); err == nil {
			t.Error("a failed HeadObject must stop the backup, not copy it under the default")
		}
	})
}
