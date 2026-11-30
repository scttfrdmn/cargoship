//go:build integration

package manifest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListAllManifests_ReportsUnreadable pins #992/#1035: a listed manifest that
// can't be read used to be skipped, so FindLatestManifestForSource answered
// without what may be the newest version.
func TestListAllManifests_ReportsUnreadable(t *testing.T) {
	bucket, _, client := getTestConfig(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("list-unreadable-%d", time.Now().UnixNano())

	good := &Manifest{Version: ManifestVersion, UploadID: "u-good", Bucket: bucket, Prefix: prefix,
		SourcePath: "/src", CreatedAt: time.Now().Add(-time.Hour)}
	require.NoError(t, good.UploadToS3(ctx, client, true))
	badKey := prefix + "/uploads/u-bad/" + ManifestFileNameGZ
	_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(badKey),
		Body: strings.NewReader("cargoship-test not gzip")})
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupS3Object(t, client, bucket, prefix+"/uploads/u-good/"+ManifestFileNameGZ)
		cleanupS3Object(t, client, bucket, badKey)
	})

	ms, err := ListAllManifests(ctx, client, bucket, prefix)
	require.Error(t, err)
	var ue *UnreadableManifestsError
	require.True(t, errors.As(err, &ue), "want *UnreadableManifestsError, got %T: %v", err, err)
	require.Len(t, ue.Manifests, 1)
	assert.Equal(t, "u-bad", ue.Manifests[0].UploadID)
	require.Len(t, ms, 1, "the readable manifests are still returned")
	assert.Equal(t, "u-good", ms[0].UploadID)

	m, err := FindLatestManifestForSource(ctx, client, bucket, prefix, "/src")
	require.Error(t, err, "an unreadable manifest may be the newest; it must not be answered around")
	assert.Nil(t, m)
	assert.Contains(t, err.Error(), "u-bad")
}
