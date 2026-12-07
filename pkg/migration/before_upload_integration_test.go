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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMigrate_BeforeUploadGatesTheUpload pins the hook the CLI's budget gate
// uses (#1249): it gets the extracted bytes, and an error stops the migration
// before anything reaches the destination.
func TestMigrate_BeforeUploadGatesTheUpload(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	entries := []entry{
		{tar.Header{Name: "data/a.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test aaaa"},
		{tar.Header{Name: "data/b.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test bbbbbbbb"},
	}
	key := fmt.Sprintf("legacy/gate-%d.tar.gz", time.Now().UnixNano())
	putTarGz(t, client, key, entries)

	refused := errors.New("over the quota")
	for _, tc := range []struct {
		name    string
		gateErr error
	}{{"refused", refused}, {"allowed", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("migrated-gate-%s-%d", tc.name, time.Now().UnixNano())
			var got, gotObjects int64 = -1, -1
			res, err := NewMigrator(&MigratorConfig{
				S3Client: client,
				BeforeUpload: func(_ context.Context, n, objects int64) error {
					got, gotObjects = n, objects
					return tc.gateErr
				},
			}).Migrate(ctx, &MigrateRequest{
				SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
				Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
				Region:        "us-east-1", TempDir: t.TempDir(), ShardCount: 2,
				SkipValidation: true, Quiet: true,
			})
			assert.EqualValues(t, len("cargoship-test aaaa")+len("cargoship-test bbbbbbbb"), got, "the hook gets the extracted bytes")
			// #1294 counted the objects a direct upload stores, one a file.
			// #1811: migrate always packs into chunks, so it stores none.
			assert.EqualValues(t, 0, gotObjects, "the hook gets no object count: a chunk count is not known before the upload")

			out, lerr := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(migrateBucket), Prefix: aws.String(prefix + "/")})
			require.NoError(t, lerr)
			if tc.gateErr != nil {
				require.ErrorIs(t, err, refused)
				assert.Nil(t, res)
				assert.Empty(t, out.Contents, "a refused migration must write nothing")
				return
			}
			require.NoError(t, err)
			require.True(t, res.Success, "errors: %v", res.Errors)
			assert.NotEmpty(t, out.Contents)
			assert.Positive(t, res.ChunksCreated)
			assert.EqualValues(t, res.ChunksCreated, res.ObjectsStored, "the result counts the objects stored, for the budget recorder")
		})
	}
}
