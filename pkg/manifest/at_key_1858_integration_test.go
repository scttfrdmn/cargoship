//go:build integration

package manifest

import (
	"bytes"
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusingKMS fails t if a write calls KMS.
type refusingKMS struct{ t *testing.T }

func (k refusingKMS) GenerateDataKey(context.Context, *kms.GenerateDataKeyInput, ...func(*kms.Options)) (*kms.GenerateDataKeyOutput, error) {
	k.t.Error("the write called KMS")
	return nil, context.Canceled
}

func (k refusingKMS) Decrypt(context.Context, *kms.DecryptInput, ...func(*kms.Options)) (*kms.DecryptOutput, error) {
	k.t.Error("the write called KMS")
	return nil, context.Canceled
}

// TestAtKey pins the write option the #1858 review round 4 adds, by which
// prune's compaction rewrites a manifest a release before #1012 stored at
// the legacy location where it is, beside its backup: a write at a key a
// read of the manifest tries, conditional as IfUnchanged makes it, and
// refused at any other key, with nothing stored.
func TestAtKey(t *testing.T) {
	bucket, client := newPrefixKeysBucket(t)
	ctx := context.Background()
	const prefix = "p"
	version := func(id, tag string) *Manifest {
		return &Manifest{Version: ManifestVersion, UploadID: id, Bucket: bucket, Prefix: prefix,
			SourcePath: "/cargoship-test-1858/" + tag}
	}

	t.Run("in place at the legacy location", func(t *testing.T) {
		const id = "u-legacy"
		data, err := version(id, "v1").ToJSONCompressed()
		require.NoError(t, err)
		legacy := "p//uploads/" + id + "/" + ManifestFileNameGZ
		_, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(legacy), Body: bytes.NewReader(data)})
		require.NoError(t, err)
		_, src, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, prefix, id, DownloadOptions{ETag: true})
		require.NoError(t, err)
		require.Equal(t, legacy, src.Key)
		assert.True(t, src.GuardsWriteOf(version(id, "v2"), false, AtKey(legacy)), "If-Match on the ETag read")

		var sent SentObject
		require.NoError(t, version(id, "v2").UploadToS3(ctx, client, true, IfUnchanged(src), AtKey(legacy), RecordSent(&sent)))
		assert.Equal(t, legacy, sent.Key)
		assert.False(t, keyExists(t, client, bucket, UploadKey(prefix, id, ManifestFileNameGZ)), "nothing at the current location")
		m, got, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, prefix, id, DownloadOptions{ETag: true})
		require.NoError(t, err)
		assert.Equal(t, legacy, got.Key)
		assert.Equal(t, "/cargoship-test-1858/v2", m.SourcePath)

		err = version(id, "v3").UploadToS3(ctx, client, true, IfUnchanged(src), AtKey(legacy))
		require.ErrorIs(t, err, ErrManifestChanged, "the write is conditional on the object read")
	})

	t.Run("at a key no read of it tries", func(t *testing.T) {
		const id = "u-elsewhere"
		for _, key := range []string{
			"p/elsewhere/" + id + "/" + ManifestFileNameGZ,
			"p//uploads/" + id + "/" + ManifestFileName, // the uncompressed name, for a compressed write
			"p//uploads/u-other/" + ManifestFileNameGZ,
		} {
			err := version(id, "v1").UploadToS3(ctx, client, true, AtKey(key))
			require.Error(t, err, key)
			assert.Contains(t, err.Error(), "is not where a read of its")
			assert.False(t, keyExists(t, client, bucket, key), "nothing is stored at %s", key)
			assert.True(t, ManifestSource{Bucket: bucket, Key: key}.GuardsWriteOf(version(id, "v1"), false, AtKey(key)),
				"a write that fails stores nothing, so no caller warns that it isn't guarded")
		}
		for _, name := range ManifestObjectKeys(prefix, id) {
			assert.False(t, keyExists(t, client, bucket, name), "nothing is stored at %s", name)
		}

		m := version(id, "v1")
		m.Encryption = &EncryptionMetadata{ManifestEncrypted: true, ManifestKMSKeyID: "alias/cargoship-test-1858"}
		err := m.UploadToS3WithEncryption(ctx, client, refusingKMS{t}, true, AtKey("p/elsewhere/"+id+"/"+EncryptedManifestFileNameGZ))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not where a read of its")
	})
}
