//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// assertPricedOnWhatS3Stores checks that the accrual entries of each upload
// the ledger holds under prefix record what S3 stores of it in each class
// (StoredBytes), which its storage is priced on (#1702): the sizes of its
// data objects in that class, by HeadObject, every object under its
// uploads/<id>/ but its manifests. Before, no record site set it, so a
// chunked upload's storage was priced on its files' bytes.
func (e *uploadEmulator) assertPricedOnWhatS3Stores(t *testing.T, prefix string) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	recorded := map[string]map[cargoconfig.StorageClass]int64{}
	for _, en := range mgr.AccrualLedger().Entries {
		if recorded[en.UploadID] == nil {
			recorded[en.UploadID] = map[cargoconfig.StorageClass]int64{}
		}
		recorded[en.UploadID][en.Class] += en.StoredBytes
	}
	require.NotEmpty(t, recorded, "the upload must be recorded")
	for id, byClass := range recorded {
		base := manifest.UploadsPrefix(prefix) + id + "/"
		s3Has := map[cargoconfig.StorageClass]int64{}
		for _, key := range e.keys(t, strings.TrimSuffix(manifest.NormalizePrefix(prefix), "/")) {
			if !strings.HasPrefix(key, base) || !strings.Contains(strings.TrimPrefix(key, base), "/") { // a manifest
				continue
			}
			h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			require.NoError(t, err, key)
			class := cargoconfig.StorageClass(h.StorageClass)
			if class == "" {
				class = cargoconfig.StorageClassStandard
			}
			s3Has[class] += aws.ToInt64(h.ContentLength)
		}
		require.NotEmpty(t, s3Has, "upload %s's data is stored under %s", id, base)
		assert.Equal(t, s3Has, byClass, "upload %s's entries record what S3 stores of it in each class", id)
	}
}

// storedChunks is what S3 stores of upload id's chunks under prefix, its
// objects and their sizes, by HeadObject: the bytes the budget prices their
// storage on (#1702), where heldUnder counts the files' bytes they hold.
func (e *uploadEmulator) storedChunks(t *testing.T, prefix, id string) (objects, stored int64) {
	t.Helper()
	ctx := context.Background()
	pager := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket),
		Prefix: aws.String(manifest.UploadKey(prefix, id, ""))})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		require.NoError(t, err)
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			if !strings.Contains(key, "/chunk-") {
				continue
			}
			h, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			require.NoError(t, err, key)
			objects++
			stored += aws.ToInt64(h.ContentLength)
		}
	}
	return objects, stored
}
