//go:build integration

package manifest

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUploadObjectToS3 pins #2062: prune's undo of a compaction stores the
// manifest it read again, and stored this release's encoding of it, not the
// bytes of its backup. A manifest a later release stored, with a field this
// one doesn't know, came back another size, so a writer that can't read its
// manifests, which tells a copy of the backup from a compaction by its size
// (#2057), took the undo for the compaction. UploadObjectToS3 stores the
// object's bytes as they are, where UploadToS3 stores the manifest, once it
// finds that they are that manifest.
func TestUploadObjectToS3(t *testing.T) {
	bucket, client := newPrefixKeysBucket(t)
	ctx := context.Background()
	const prefix, id = "p", "u-2062"
	key := UploadKey(prefix, id, ManifestFileNameGZ)
	const backup = "p/uploads/u-2062/manifest.json.gz.pre-compact.bak"
	m := &Manifest{Version: ManifestVersion, UploadID: id, Bucket: bucket, Prefix: prefix,
		SourcePath: "/cargoship-test-2062/v1"}
	data, err := m.ToJSON()
	require.NoError(t, err)
	gz := func(t *testing.T, j []byte) []byte {
		t.Helper()
		b, err := gzipBytes(j)
		require.NoError(t, err)
		return b
	}
	put := func(t *testing.T, k string, body []byte) {
		t.Helper()
		_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(k),
			Body: bytes.NewReader(body)})
		require.NoError(t, err)
	}
	stored := func(t *testing.T, k string) ([]byte, string) {
		t.Helper()
		out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
		require.NoError(t, err)
		defer func() { _ = out.Body.Close() }()
		b, err := io.ReadAll(out.Body)
		require.NoError(t, err)
		return b, aws.ToString(out.ETag)
	}

	t.Run("stores the object's bytes, as a later release stored them", func(t *testing.T) {
		later := gz(t, append([]byte(`{"cargoship_test_2062":"a field a later release stores, which this one doesn't know",`),
			data[1:]...))
		put(t, backup, later)
		require.NoError(t, m.UploadToS3(ctx, client, true), "the compaction, as it were")
		_, src, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, prefix, id, DownloadOptions{ETag: true})
		require.NoError(t, err)

		var sent SentObject
		require.NoError(t, m.UploadObjectToS3(ctx, client, bucket, backup, IfUnchanged(src), RecordSent(&sent)))
		body, etag := stored(t, key)
		bak, bakETag := stored(t, backup)
		assert.True(t, bytes.Equal(bak, body), "the object is the backup, byte for byte: %d bytes, the backup %d",
			len(body), len(bak))
		assert.Equal(t, bakETag, etag, "of its ETag")
		assert.Equal(t, etag, sent.ETag, "the write records the ETag it stored")
		h, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		require.NoError(t, err)
		assert.Equal(t, "gzip", aws.ToString(h.ContentEncoding), "stored as UploadToS3 stores it")
		assert.Equal(t, "application/json", aws.ToString(h.ContentType))
	})

	for _, tc := range []struct {
		name string
		body func(t *testing.T) []byte
	}{
		{"refuses another manifest's object, and sends nothing", func(t *testing.T) []byte {
			other := *m
			other.SourcePath = "/cargoship-test-2062/another"
			j, err := other.ToJSON()
			require.NoError(t, err)
			return gz(t, j)
		}},
		{"refuses an object that isn't gzip, and sends nothing", func(*testing.T) []byte { return data }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			put(t, backup, tc.body(t))
			require.NoError(t, m.UploadToS3(ctx, client, true))
			before, _ := stored(t, key)

			var sent SentObject
			err := m.UploadObjectToS3(ctx, client, bucket, backup, RecordSent(&sent))
			require.ErrorIs(t, err, ErrNotThisManifest)
			assert.Empty(t, sent.Key, "nothing is sent")
			after, _ := stored(t, key)
			assert.True(t, bytes.Equal(before, after), "the manifest is as it was")
		})
	}

	// #2087 review (a0056): the write goes to the bucket the manifest
	// records, the read to bucket. A manifest of an upload copied from
	// another bucket records that one: storing the copy there, by a write
	// whose condition (IfUnchanged) was on bucket's manifest, wrote another
	// bucket's object with none. It is refused, and nothing is sent.
	t.Run("refuses a manifest that records another bucket, and sends nothing", func(t *testing.T) {
		copied := *m
		copied.Bucket = "cargoship-test-2087-recorded-elsewhere"
		j, err := copied.ToJSON()
		require.NoError(t, err)
		put(t, backup, gz(t, j))

		var sent SentObject
		err = copied.UploadObjectToS3(ctx, client, bucket, backup, RecordSent(&sent))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `records bucket "cargoship-test-2087-recorded-elsewhere", where it would be `+
			"stored, not "+bucket)
		assert.Empty(t, sent.Key, "nothing is sent")
	})
}
