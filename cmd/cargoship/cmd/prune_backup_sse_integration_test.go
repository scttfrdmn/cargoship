//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_PreCompactBackupKeepsSSEKMS pins #1086. The .pre-compact.bak copy
// prune makes before it rewrites a manifest set no SSE, so it landed under the
// bucket default even when the manifest was SSE-KMS under the upload's key.
func TestPrune_PreCompactBackupKeepsSSEKMS(t *testing.T) {
	e := newUploadEmulator(t) // skips without the emulator: it creates a KMS key
	key := e.newKey(t)
	ctx := context.Background()

	// writeChain stores v1 ← v2 under prefix; put writes each manifest.
	writeChain := func(prefix string, enc *manifest.EncryptionMetadata, put func(*manifest.Manifest)) (v1, v2 string) {
		v1, v2 = "20260101-"+prefix+"-1", "20260102-"+prefix+"-2"
		for i, id := range []string{v1, v2} {
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, DatasetID: v1, VersionOrdinal: i + 1,
				Bucket: e.bucket, Prefix: prefix, Encryption: enc, CreatedAt: time.Date(2026, 1, 1+i, 0, 0, 0, 0, time.UTC),
				Files: []manifest.FileEntry{{Path: fmt.Sprintf("/src/f%d", i), Size: 1, S3Key: prefix + "/uploads/" + id + "/files/f", ObjectETag: "e", Mode: new(uint32(0o644))}}}
			if i == 1 {
				m.PreviousManifestID = v1
			}
			// #1858 review round 2: prune deletes nothing while a kept
			// version names an object that isn't stored. It is stored
			// before the manifest, as an upload stores its data: prune
			// reads the chain through the guard (#2614), which takes data
			// S3 dates after its manifest as no sign of how it was stored,
			// and refused the chain whenever a second turned between them.
			// The #2697 review: under the key, as an upload under it
			// stores its data. With its data outside KMS, prune refuses to
			// store anything under a key the operator doesn't vouch for.
			_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(m.Files[0].S3Key),
				Body: bytes.NewReader([]byte("f")), ServerSideEncryption: types.ServerSideEncryptionAwsKms,
				SSEKMSKeyId: aws.String(key)})
			require.NoError(t, err)
			put(m)
		}
		return v1, v2
	}
	prune := func(prefix, datasetID string) {
		t.Helper()
		c := NewDatasetCmd()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetArgs([]string{"prune", "s3://" + e.bucket + "/" + prefix, "--dataset-id", datasetID, "--keep-last", "1", "--force", "--region", testRegion})
		c.SilenceUsage = true
		require.NoError(t, c.Execute(), out.String())
	}
	backupSSE := func(prefix, id string) *s3.HeadObjectOutput {
		t.Helper()
		h, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(prefix + "/uploads/" + id + "/manifest.json.gz.pre-compact.bak")})
		require.NoError(t, err)
		return h
	}

	t.Run("the upload's data key", func(t *testing.T) {
		v1, v2 := writeChain("bak-datakey", &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}, func(m *manifest.Manifest) {
			require.NoError(t, m.UploadToS3(ctx, e.s3, true))
		})
		prune("bak-datakey", v1)
		h := backupSSE("bak-datakey", v2)
		assert.Equal(t, types.ServerSideEncryptionAwsKms, h.ServerSideEncryption, "the backup must be SSE-KMS like the manifest")
		assert.Equal(t, key, aws.ToString(h.SSEKMSKeyId))
	})

	t.Run("the source object's KMS key", func(t *testing.T) {
		// A manifest stored SSE-KMS with no data key recorded (written by an
		// older release under a KMS bucket default, say).
		v1, v2 := writeChain("bak-source", nil, func(m *manifest.Manifest) {
			data, err := m.ToJSONCompressed()
			require.NoError(t, err)
			_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key:  aws.String(fmt.Sprintf("%s/uploads/%s/%s", m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)),
				Body: bytes.NewReader(data), ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(key)})
			require.NoError(t, err)
		})
		prune("bak-source", v1)
		h := backupSSE("bak-source", v2)
		assert.Equal(t, types.ServerSideEncryptionAwsKms, h.ServerSideEncryption, "the backup must keep the source's SSE-KMS")
		assert.Equal(t, key, aws.ToString(h.SSEKMSKeyId))
	})
}
