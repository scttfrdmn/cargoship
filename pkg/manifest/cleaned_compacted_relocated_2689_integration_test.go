//go:build integration

package manifest

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listingOnlyUnder is c, with S3 denying a ListObjectsV2 whose prefix isn't
// under prefix, as it does for a role whose s3:ListBucket is conditioned on
// it. It counts the denials in denied.
func listingOnlyUnder(c *s3.Client, prefix string, denied *int) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("listOnlyUnder2689", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && !strings.HasPrefix(aws.ToString(l.Prefix), prefix) {
			*denied++
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// TestDownloadFromS3_ARelocatedCompactedVersionListsNothingOutsideIt pins
// #2689 review round 9, 2. A copy of the compacted version under z//w, its
// manifest recording x//y, reads the files a prune merged into it under
// z//w (ObjectKeys.Key), as it does every other key of it. Its read still
// listed the uploads/ trees of x/y, the prefix the version records as
// path.Join cleaned it, so a role allowed s3:ListBucket under z//w alone
// was refused those files, with "Allow s3:ListBucket … x/y/uploads/". It
// lists nothing outside z//w now, and the files are read under it.
func TestDownloadFromS3_ARelocatedCompactedVersionListsNothingOutsideIt(t *testing.T) {
	ctx := context.Background()
	bucket, client := newPrefixKeysBucket(t)
	m := compacted2689()
	m.Bucket = bucket
	require.NoError(t, m.UploadToS3(ctx, client, true))
	for _, key := range []string{"uploads/v2/" + ManifestFileNameGZ} {
		_, err := client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(bucket), Key: aws.String("z//w/" + key),
			CopySource: aws.String(bucket + "/x//y/" + key)})
		require.NoError(t, err)
	}
	for _, f := range m.Files {
		key := "z//w/" + strings.TrimPrefix(f.S3Key, "x/y/")
		_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key),
			Body: strings.NewReader(body2689(f.Path))})
		require.NoError(t, err)
	}

	denied := 0
	got, err := DownloadFromS3(ctx, listingOnlyUnder(client, "z//w/", &denied), bucket, "z//w", "v2")
	require.NoError(t, err)
	require.Equal(t, "x//y", got.Prefix, "a copy, recording the prefix it was written under")
	assert.Zero(t, denied, "the read listed outside z//w")
	require.NoError(t, got.Files[0].ancestorErr)
	assert.True(t, got.Files[0].ancestorKey)

	const want = "z//w/uploads/v1/files/data.bin"
	k := NewObjectKeys(got, "z//w")
	require.Equal(t, want, k.Key(got.Files[0].S3Key))
	require.NoError(t, k.CompactedRootErr(want))
	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(want)})
	require.NoError(t, err)
	body, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	assert.Equal(t, body2689("/src/data.bin"), string(body))
}
