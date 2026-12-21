package s3listtest

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestServer lists as S3 does, over pages: in key order, under the prefix,
// each common prefix once, from StartAfter; and answers 501 to any request
// but a listing.
func TestServer(t *testing.T) {
	srv := NewServer(t, Keys("p/a", "p/b/1", "p/b/2", "p/c", "p/d/1", "q/x"), nil)
	c := srv.Client()
	pages := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String("bucket"),
		Prefix: aws.String("p/"), Delimiter: aws.String("/"), MaxKeys: aws.Int32(1), StartAfter: aws.String("p/a")})
	var got []string
	for pages.HasMorePages() {
		page, err := pages.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			got = append(got, aws.ToString(o.Key))
		}
		for _, p := range page.CommonPrefixes {
			got = append(got, aws.ToString(p.Prefix))
		}
	}
	assert.Equal(t, []string{"p/b/", "p/c", "p/d/"}, got)
	assert.Len(t, srv.Requests(), 3)

	_, err := c.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String("bucket"), Key: aws.String("p/a")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "501")
}
