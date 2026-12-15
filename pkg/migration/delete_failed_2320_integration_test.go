//go:build integration

package migration

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMigrate_AFailedDeleteOfTheOriginalIsNoSuccess pins #2320's review: the
// DeleteObject of the original failed, and the migration said Success, so
// `migrate --delete-original` exited 0 with the original still there. The
// result says the delete failed now, and isn't a success, while the new
// upload is stored.
func TestMigrate_AFailedDeleteOfTheOriginalIsNoSuccess(t *testing.T) {
	ctx := context.Background()
	key := fmt.Sprintf("legacy/delete-fails-%d.tar.gz", time.Now().UnixNano())
	denied := errors.New("AccessDenied: cargoship-test 2320 can't delete the original")
	failDelete := func(stack *middleware.Stack) error {
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("cargoshipTestFailDelete",
			func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (
				middleware.InitializeOutput, middleware.Metadata, error) {
				if d, ok := in.Parameters.(*s3.DeleteObjectInput); ok && aws.ToString(d.Key) == key {
					return middleware.InitializeOutput{}, middleware.Metadata{}, denied
				}
				return next.HandleInitialize(ctx, in)
			}), middleware.Before)
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = true
		o.APIOptions = append(o.APIOptions, failDelete)
	})
	putTarGz(t, client, key, []entry{{tar.Header{Name: "data/a.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test 2320"}})

	res, err := NewMigrator(&MigratorConfig{S3Client: client}).Migrate(ctx, &MigrateRequest{
		SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
		Destination:   fmt.Sprintf("s3://%s/migrated-delete-fails-%d", migrateBucket, time.Now().UnixNano()),
		Region:        "us-east-1", TempDir: t.TempDir(), DeleteOriginal: true, ShardCount: 2,
		SkipValidation: true, Quiet: true,
	})
	require.NoError(t, err)
	assert.False(t, res.Success, "the original was asked to go, and it is still there")
	assert.False(t, res.OriginalArchiveDeleted)
	assert.Contains(t, res.OriginalDeleteFailed, "cargoship-test 2320 can't delete the original")
	assert.Empty(t, res.OriginalDeleteRefused, "the delete was tried, not refused")
	assert.NotEmpty(t, res.UploadID, "the migration itself is stored")
	assert.EqualValues(t, 1, res.FilesUploaded)
	_, headErr := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(migrateBucket), Key: aws.String(key)})
	assert.NoError(t, headErr, "the original is still there")
}
