//go:build integration

package manifest

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDownloadFromS3WithOptions_RootedSlashLocation pins the manifest read of
// #2545. A sync before v0.44.0 to s3://b//x/, typed with the trailing slash,
// which upload trimmed and sync didn't, recorded the prefix "/x/" and stored
// the upload under /x//uploads/<id>/, where no read looked, so no command
// could read it. A read with RootedLocation looks there after /x/uploads/,
// by any spelling of the prefix, and says it read there.
func TestDownloadFromS3WithOptions_RootedSlashLocation(t *testing.T) {
	ctx := context.Background()
	const id = "20261217-2545"
	slashed := "/x//uploads/" + id + "/" + ManifestFileNameGZ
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
		put(t, client, bucket, slashed, "/x/", "/slashed")

		_, _, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, "x", id, DownloadOptions{})
		require.Error(t, err)
		assert.True(t, isNotFound(err), "without the option nothing looks there: %v", err)

		for _, prefix := range []string{"x", "/x", "x/", "/x/"} {
			m, src, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, prefix, id, DownloadOptions{RootedLocation: true})
			require.NoError(t, err, prefix)
			assert.Equal(t, "/slashed", m.SourcePath, prefix)
			src.Stored = time.Time{}
			assert.Equal(t, ManifestSource{Bucket: bucket, Key: slashed, Rooted: true}, src, prefix)
		}
	})

	// That sync stored there a manifest that records "/x/". One that records
	// another prefix, "/x" among them, was moved or written there by hand,
	// and is refused, as one under /x/uploads/ is (#2529 review, I1).
	t.Run("one that records another prefix is refused", func(t *testing.T) {
		for _, recorded := range []string{"x", "/x", "", "/y/", "x/"} {
			bucket, client := newPrefixKeysBucket(t)
			put(t, client, bucket, slashed, recorded, "/planted")
			m, _, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, "x", id, DownloadOptions{RootedLocation: true})
			require.Error(t, err, "%q", recorded)
			assert.Nil(t, m)
			assert.False(t, isNotFound(err), "%v", err)
			assert.Contains(t, err.Error(), fmt.Sprintf("the manifest of upload %s at s3://%s/%s records the prefix %q, "+
				"which no release stored there: a release before v0.44.0 stored one that records %q", id, bucket, slashed,
				recorded, "/x/"))
		}
	})

	// A read takes the first location that holds a manifest, and a refusal
	// of the first leaves that unknown: the one under /x//uploads/ isn't
	// read, and the refusal names the root S3 refused.
	t.Run("a refusal of /x/uploads/ isn't passed by", func(t *testing.T) {
		bucket, client := newPrefixKeysBucket(t)
		put(t, client, bucket, slashed, "/x/", "/slashed")
		denied := s3.New(client.Options(), func(o *s3.Options) {
			o.APIOptions = append(o.APIOptions, denyGetsUnder2545("/x/uploads/"))
		})
		m, _, err := DownloadFromS3WithOptions(ctx, denied, nil, bucket, "x", id, DownloadOptions{RootedLocation: true})
		require.Error(t, err)
		assert.Nil(t, m)
		assert.True(t, isNotFound(err), "%v", err)
		assert.Contains(t, err.Error(), "S3 refused the read of s3://"+bucket+"//x/uploads/"+id+"/, where it may be, as a "+
			"release before v0.44.0 stored an upload to s3://"+bucket+"//x there: ")
		rr := (*RootedReadRefusedError)(nil)
		require.ErrorAs(t, err, &rr)
		assert.Equal(t, "/x/uploads/"+id+"/", rr.Root())
	})

	t.Run("a refusal of /x//uploads/ alone names it", func(t *testing.T) {
		bucket, client := newPrefixKeysBucket(t)
		denied := s3.New(client.Options(), func(o *s3.Options) {
			o.APIOptions = append(o.APIOptions, denyGetsUnder2545("/x//uploads/"))
		})
		_, _, err := DownloadFromS3WithOptions(ctx, denied, nil, bucket, "x", id, DownloadOptions{RootedLocation: true})
		require.Error(t, err)
		assert.True(t, isNotFound(err), "%v", err)
		assert.Contains(t, err.Error(), "S3 refused the read of s3://"+bucket+"//x//uploads/"+id+"/, where it may be, as a "+
			"sync before v0.44.0 stored one to s3://"+bucket+"//x/ there: ")
		rr := (*RootedReadRefusedError)(nil)
		require.ErrorAs(t, err, &rr)
		assert.Equal(t, "/x//uploads/"+id+"/", rr.Root())
	})
}

// denyGetsUnder2545 answers a GetObject of a key under prefix with
// AccessDenied, as S3 answers a role whose policy doesn't cover it.
func denyGetsUnder2545(prefix string) func(*middleware.Stack) error {
	return func(stack *middleware.Stack) error {
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("deny-gets-2545",
			func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (
				middleware.InitializeOutput, middleware.Metadata, error) {
				if get, ok := in.Parameters.(*s3.GetObjectInput); ok && strings.HasPrefix(aws.ToString(get.Key), prefix) {
					return middleware.InitializeOutput{}, middleware.Metadata{},
						&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
				}
				return next.HandleInitialize(ctx, in)
			}), middleware.Before)
	}
}
