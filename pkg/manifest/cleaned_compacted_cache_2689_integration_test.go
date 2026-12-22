//go:build integration

package manifest

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingLists is c, counting its ListObjectsV2 requests in n, and failing
// the first fail of them with AccessDenied.
func countingLists(c *s3.Client, n *atomic.Int64, fail int64) *s3.Client {
	count := middleware.InitializeMiddlewareFunc("countLists2689", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if _, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && n.Add(1) <= fail {
			return middleware.InitializeOutput{}, middleware.Metadata{}, fmt.Errorf("AccessDenied")
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(count, middleware.After)
		})
	})
}

// TestDownloadFromS3_ListsACleanedPrefixOnceAProcess pins #2689 review round
// 9: every read of a compacted version from S3 listed the uploads/ trees of
// the prefix as path.Join cleaned it (markMoved), each version of a chain,
// each re-read and shell's on each command, read-only commands included.
// The verdict is kept for the process now, so the version read three times
// lists them once, a few LISTs for its roots, not one for every page of
// their files/. A listing that fails isn't kept: the next read lists again,
// and marks the file.
func TestDownloadFromS3_ListsACleanedPrefixOnceAProcess(t *testing.T) {
	ctx := context.Background()
	bucket, client := newPrefixKeysBucket(t)
	m := compacted2689()
	m.Bucket = bucket
	require.NoError(t, m.UploadToS3(ctx, client, true))
	for _, f := range m.Files {
		_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(f.S3Key),
			Body: strings.NewReader(body2689(f.Path))})
		require.NoError(t, err)
	}
	// Four more roots of 1,100 files each, more than a page.
	const roots, files = 4, 1100
	for r := range roots {
		for i := range files {
			_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket),
				Key: aws.String(fmt.Sprintf("x/y/uploads/r%d/files/f%05d", r, i)), Body: strings.NewReader("f")})
			require.NoError(t, err)
		}
	}

	var lists atomic.Int64
	counted := countingLists(client, &lists, 0)
	first := int64(0)
	for read := range 3 {
		got, err := DownloadFromS3(ctx, counted, bucket, "x//y", "v2")
		require.NoError(t, err)
		assert.True(t, got.Files[0].ancestorKey, "read %d: the root's file is read where its upload stored it", read)
		if read == 0 {
			first = lists.Load()
		}
	}
	require.Positive(t, first)
	assert.LessOrEqual(t, first, int64(2*(roots+2)+4), "a LIST or two a root of x/y/uploads/, and one of each other tree")
	// #2778 review round 2, 4: the check of notes.txt, the version's own file
	// under x/y (markOwnCleanedRoots), keeps nothing past a read, so each
	// later read lists that root in each tree, four LISTs, and not the trees.
	assert.Equal(t, first+2*4, lists.Load(), "a later read of the version listed the trees again")

	var failed atomic.Int64
	failing := countingLists(client, &failed, 1)
	got, err := DownloadFromS3(ctx, failing, bucket, "x//y", "v2")
	require.NoError(t, err)
	require.False(t, got.Files[0].ancestorKey)
	require.Error(t, got.Files[0].ancestorErr, "the failed listing goes with the file")
	got, err = DownloadFromS3(ctx, failing, bucket, "x//y", "v2")
	require.NoError(t, err)
	assert.True(t, got.Files[0].ancestorKey, "the failed listing was kept")
	assert.NoError(t, got.Files[0].ancestorErr)
}
