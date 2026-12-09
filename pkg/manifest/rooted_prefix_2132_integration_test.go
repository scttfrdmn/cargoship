//go:build integration

package manifest

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDownloadFromS3WithOptions_RootedLocation pins the manifest read of
// #2132. A release before v0.44.0 stored an upload to s3://b//x under
// /x/uploads/<id>/, where no read looked, so no command could read it. A read
// with RootedLocation looks there last, by any spelling of the prefix, and
// says it read there. Without the option, as every writer and lister reads,
// nothing looks there.
func TestDownloadFromS3WithOptions_RootedLocation(t *testing.T) {
	ctx := context.Background()
	const id = "20261209-2132"
	rooted := "/x/uploads/" + id + "/" + ManifestFileNameGZ
	put := func(t *testing.T, client *s3.Client, bucket, key, prefix, source string) {
		t.Helper()
		m := &Manifest{Version: "2.2", UploadID: id, Bucket: bucket, Prefix: prefix, SourcePath: source}
		data, err := m.ToJSON()
		require.NoError(t, err)
		gz, err := gzipBytes(data)
		require.NoError(t, err)
		_, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(gz)})
		require.NoError(t, err)
	}

	t.Run("read there, by any spelling of the prefix", func(t *testing.T) {
		bucket, client := newPrefixKeysBucket(t)
		put(t, client, bucket, rooted, "/x", "/rooted")

		_, _, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, "x", id, DownloadOptions{})
		require.Error(t, err)
		assert.True(t, isNotFound(err), "without the option nothing looks there: %v", err)

		for _, prefix := range []string{"x", "/x", "x/"} {
			m, src, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, prefix, id, DownloadOptions{RootedLocation: true})
			require.NoError(t, err, prefix)
			assert.Equal(t, "/rooted", m.SourcePath, prefix)
			assert.Equal(t, ManifestSource{Bucket: bucket, Key: rooted, Rooted: true}, src, prefix)
		}
	})

	t.Run("the current location first", func(t *testing.T) {
		bucket, client := newPrefixKeysBucket(t)
		put(t, client, bucket, rooted, "/x", "/rooted")
		current := UploadKey("x", id, ManifestFileNameGZ)
		put(t, client, bucket, current, "x", "/current")

		m, src, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, "x", id, DownloadOptions{RootedLocation: true})
		require.NoError(t, err)
		assert.Equal(t, "/current", m.SourcePath)
		assert.Equal(t, ManifestSource{Bucket: bucket, Key: current}, src)
	})

	t.Run("none there either", func(t *testing.T) {
		bucket, client := newPrefixKeysBucket(t)
		_, _, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, "x", id, DownloadOptions{RootedLocation: true})
		require.Error(t, err)
		assert.True(t, isNotFound(err), "%v", err)
		assert.NotContains(t, err.Error(), "refused")
	})

	// S3 refuses a read of a key outside the caller's policy, and of a
	// missing key without s3:ListBucket. The read then fails as it did
	// before the option, as a not-found, and names the refusal.
	t.Run("a refusal there is the not-found, named", func(t *testing.T) {
		bucket, client := newPrefixKeysBucket(t)
		put(t, client, bucket, rooted, "/x", "/rooted")
		denied := s3.New(client.Options(), func(o *s3.Options) { o.APIOptions = append(o.APIOptions, denyRootedGets2132) })

		_, _, err := DownloadFromS3WithOptions(ctx, denied, nil, bucket, "x", id, DownloadOptions{RootedLocation: true})
		require.Error(t, err)
		assert.True(t, isNotFound(err), "%v", err)
		assert.False(t, isAccessDenied(err), "%v", err)
		assert.Contains(t, err.Error(), "S3 refused the read of s3://"+bucket+"//x/uploads/"+id+"/, where a release before v0.44.0 "+
			"stored an upload to s3://"+bucket+"//x: ")
		assert.Contains(t, err.Error(), "AccessDenied")
	})
}

// denyRootedGets2132 answers AccessDenied to a GetObject of a key with a
// leading slash, as S3 answers one outside the caller's policy.
func denyRootedGets2132(stack *middleware.Stack) error {
	return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("deny-rooted-gets-2132",
		func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			if get, ok := in.Parameters.(*s3.GetObjectInput); ok && strings.HasPrefix(aws.ToString(get.Key), "/") {
				return middleware.InitializeOutput{}, middleware.Metadata{}, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
			}
			return next.HandleInitialize(ctx, in)
		}), middleware.Before)
}
