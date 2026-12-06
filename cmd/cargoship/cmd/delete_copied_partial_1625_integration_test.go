//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDelete_ACopiedPartialManifestIsUnreadable: a partial manifest that
// records another upload ID than the one it is stored as was copied or moved
// from that upload, as a final manifest that does is (#1426). delete's guard
// read it as the upload it records: here the one being deleted, so the copy,
// which names its objects, was skipped as that upload itself and the delete
// went ahead. Such a partial manifest is unreadable now, and refuses the
// delete as a copied final manifest does (review round 2 of #1700).
func TestDelete_ACopiedPartialManifestIsUnreadable(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "copied-partial-1625"
	m, _ := e.uploadChunked(t, prefix)
	finalKey := manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)
	ctx := context.Background()
	got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(finalKey)})
	require.NoError(t, err)
	body, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	require.NoError(t, got.Body.Close())
	const copied = "20261205-0123456789abcdef"
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(prefix + "/uploads/" + copied + "/" + manifest.PartialManifestFileNameGZ), Body: bytes.NewReader(body)})
	require.NoError(t, err)
	staleListing(t, nil)

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID
	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, "delete went ahead past a partial manifest it read as another upload:\n%s", out)
	assert.Contains(t, err.Error(), copied)
	assert.Contains(t, err.Error(), "--allow-unreadable")
	assert.Contains(t, err.Error()+out, "records upload ID "+m.UploadID, "the reason names the upload the copy records")
	assert.Contains(t, e.keys(t, prefix), finalKey, "nothing may be deleted")
}
