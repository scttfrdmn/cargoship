package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/s3list/s3listtest"
)

// TestOpenKeys_NamesEveryMultipartUploadListed pins the #2877 review: the
// multipart uploads delete listed under its own roots, which its look for a
// nested upload root takes in as listed, held only the newest one receiving
// parts (activeKey), so a nested root that another running one marked went
// unnamed. Each one listed is named, stale or running, and each kept open.
func TestOpenKeys_NamesEveryMultipartUploadListed(t *testing.T) {
	const own, inner = "p/uploads/u/shard-0/chunk-9.tar.zst", "p/uploads/u/inner/uploads/c/shard-0/chunk-1.tar.zst"
	const stale = "p/uploads/u/inner/uploads/d/shard-0/chunk-0.tar.zst"
	ups := []s3listtest.Upload{
		{Key: own, UploadID: "up-own", Initiated: time.Now().Add(-2 * time.Hour)},
		{Key: inner, UploadID: "up-inner", Initiated: time.Now().Add(-2 * time.Hour)},
	}
	x := &xmlMultipart{list: s3listtest.NewServer(t, nil, ups).Client(), uploads: ups}
	st, err := listOpenUploads(context.Background(), x, "bucket", "p", "u")
	require.NoError(t, err)
	require.Empty(t, st.stale, "each received a part a minute ago")
	assert.ElementsMatch(t, []string{own, inner}, openKeys(&st), "both running ones are named, not only the newest")

	st.stale = append(st.stale, types.MultipartUpload{Key: aws.String(stale)})
	assert.ElementsMatch(t, []string{own, inner, stale}, openKeys(&st), "a stale one is named too")
}
