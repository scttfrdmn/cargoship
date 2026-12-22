//go:build integration

package manifest

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDownloads_ReadARootedUploadsFilesWherePathJoinStoredThem pins #2143 on
// the emulator. A release before v0.44.0 recorded the prefix "/x//y" for a
// direct upload to s3://b//x//y, stored its manifest under
// /x//y/uploads/<id>/, and its files where path.Join put them, under
// /x/y/uploads/<id>/: v0.43.1 at "<id>/<path>", and a v0.44.0–v0.51.1
// resume of its state at "<id>/files/<path>", with the manifest under
// x//y/uploads/<id>/. The readers looked for each file at the key without
// the slash, where nothing is, and with nothing under /x//y/uploads/<id>/,
// took the second for a moved manifest. Each read now marks such a manifest
// held rooted (HeldRooted), and its files resolve where they are, so a
// read of them finds them.
//
// The emulator before v0.136.0 stored a body at the key with its leading "/"
// dropped and its "//" collapsed (#2142), and in an unversioned bucket a
// delete of one spelling deleted the others, so a pin that held two
// spellings of a key could pass or fail for that reason. It keeps every
// spelling apart now, as S3 does. This one runs in a versioned bucket, which
// kept existence and deletes per exact key then, stores one spelling of
// each key, and checks that a HEAD of the other spelling of the file and of
// the manifest, and a listing of the root the manifest isn't in, find
// nothing. The file and the manifest have different names, so their bodies
// didn't collapse to one there either.
func TestDownloads_ReadARootedUploadsFilesWherePathJoinStoredThem(t *testing.T) {
	ctx := context.Background()
	const id = "20261210-2143"
	for _, tc := range []struct {
		name, manifestKey, file string
		opts                    DownloadOptions
	}{
		{name: "v0.43.1", manifestKey: "/x//y/uploads/" + id + "/" + ManifestFileNameGZ,
			file: "/x/y/uploads/" + id + "/a.txt", opts: DownloadOptions{RootedLocation: true}},
		{name: "a v0.44.0–v0.51.1 resume of its state", manifestKey: "x//y/uploads/" + id + "/" + ManifestFileNameGZ,
			file: "/x/y/uploads/" + id + "/files/a.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket, client := newPrefixKeysBucket(t)
			_, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
				VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}})
			require.NoError(t, err)
			put := func(key string, body []byte) {
				_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key),
					Body: bytes.NewReader(body)})
				require.NoError(t, err)
			}
			m := &Manifest{Version: "2.2", UploadID: id, Bucket: bucket, Prefix: "/x//y", SourcePath: "/src", TotalFiles: 1,
				Files: []FileEntry{{Path: "/src/a.txt", S3Key: tc.file, Size: 4}}}
			data, err := m.ToJSON()
			require.NoError(t, err)
			gz, err := gzipBytes(data)
			require.NoError(t, err)
			put(tc.manifestKey, gz)
			put(tc.file, []byte("2143"))
			otherManifest := "/" + tc.manifestKey
			if tc.manifestKey[0] == '/' {
				otherManifest = tc.manifestKey[1:]
			}
			for _, other := range []string{tc.file[1:], otherManifest} {
				_, err = client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(other)})
				require.True(t, IsNotFound(err), "the emulator must hold nothing at %s (#2142): %v", other, err)
			}
			otherRoot := otherManifest[:strings.LastIndex(otherManifest, "/")+1] // not path.Dir, which cleans the "//"
			listed, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
				Prefix: aws.String(otherRoot)})
			require.NoError(t, err)
			require.Empty(t, listed.Contents, "the emulator lists %s under %s (#2142)", tc.manifestKey, otherRoot)

			got, _, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, "x//y", id, tc.opts)
			require.NoError(t, err)
			keys := NewObjectKeys(got, "x//y")
			key := keys.Key(tc.file)
			assert.Equal(t, tc.file, key, "the file is read where it is")
			out, err := getStoredObject(ctx, client, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}, keys)
			require.NoError(t, err)
			body, err := io.ReadAll(out.Body)
			require.NoError(t, out.Body.Close())
			require.NoError(t, err)
			assert.Equal(t, "2143", string(body))
		})
	}
}
