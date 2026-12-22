//go:build integration

package cmd

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// bucketKeys2663 lists every object key of the emulator's bucket.
func bucketKeys2663(t *testing.T, e *uploadEmulator) []string {
	t.Helper()
	var keys []string
	p := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket)})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys
}

// plantPriorKey2663 stores at the bucket root, as anyone who may PutObject
// in the bucket can, a version of v1's dataset whose first chunk's prior key
// (#1637) is victim, as #2734 plants one for prune: it claims format 2.0,
// which a writer before #1637 wrote, and the bucket "uploads/<its id>", and
// names that chunk "uploads/<its id>/<victim>", in its own root. The
// resolution before #1637 strips that bucket from it. It returns the
// planted version.
func (e *uploadEmulator) plantPriorKey2663(t *testing.T, v1 *manifest.Manifest, victim string) *manifest.Manifest {
	t.Helper()
	p := *v1
	p.UploadID = "20200101-0000000000002663"
	p.CreatedAt = v1.CreatedAt.Add(-time.Hour)
	p.Bucket = "uploads/" + p.UploadID
	p.Version = "2.0"
	rekey := map[string]string{}
	p.Chunks = slices.Clone(v1.Chunks)
	for i := range p.Chunks {
		k := p.Chunks[i].S3Key
		rekey[k] = strings.Replace(k, v1.UploadID, p.UploadID, 1)
		if i == 0 {
			rekey[k] = "uploads/" + p.UploadID + "/" + victim
		}
		p.Chunks[i].S3Key = rekey[k]
	}
	p.Files = slices.Clone(v1.Files)
	for i := range p.Files {
		if k, ok := rekey[p.Files[i].S3Key]; ok {
			p.Files[i].S3Key = k
		}
	}
	p.Shards = slices.Clone(v1.Shards)
	for i := range p.Shards {
		p.Shards[i].ChunkKeys = slices.Clone(p.Shards[i].ChunkKeys)
		for j, k := range p.Shards[i].ChunkKeys {
			if n, ok := rekey[k]; ok {
				p.Shards[i].ChunkKeys[j] = n
			}
		}
	}
	at := manifest.NewObjectKeys(&p, p.Prefix)
	prior, ok := at.PriorObjectKey(at.Key(p.Chunks[0].S3Key))
	require.True(t, ok, "the chunk has a prior key")
	require.Equal(t, victim, prior)
	body, err := p.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey("", p.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
	return &p
}

// TestDelete_RefusesAPriorKeyOutsideItsRoots pins delete's half of #2734
// (#2762 review, for #2663's B8). Delete deletes a chunk's prior key
// (#1637), where a writer before #1637 may have stored the chunk, when the
// object is at none of its other keys and no upload's manifest is stored in
// a root it is in (deletablePriors). A version planted at the bucket root
// that claims format 2.0 and the bucket "uploads/<its id>", with a chunk at
// "uploads/<its id>/<key>", has the prior key <key>, any object of the
// bucket, and its delete deleted that object. Now delete refuses, exit 1,
// in a dry run too, with nothing deleted, unless --allow-outside-objects,
// as prune refuses it. Where the chunk is at its key, the object at the
// prior key is another, which delete keeps as before, and it deletes the
// rest.
func TestDelete_RefusesAPriorKeyOutsideItsRoots(t *testing.T) {
	const line = "cargoship-test 2663 delete ......................................\n"
	for _, tc := range []struct {
		name string
		// atKey stores the planted chunk at its key too.
		atKey bool
	}{
		{name: "the chunk at none of its keys"},
		{name: "the chunk at its key", atKey: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
			require.NoError(t, e.sync(t, src, ""))
			var v1 *manifest.Manifest
			for _, k := range bucketKeys2663(t, e) {
				if id, name, ok := strings.Cut(strings.TrimPrefix(k, "uploads/"), "/"); ok &&
					name == manifest.ManifestFileNameGZ {
					m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, "", id)
					require.NoError(t, err)
					v1 = m
				}
			}
			require.NotNil(t, v1)
			require.NotEmpty(t, v1.Chunks, "v1 must be chunked")
			const victim = "notes/2663.txt"
			e.putObject(t, victim, "cargoship-test 2663: an object of the bucket no manifest here names\n")
			planted := e.plantPriorKey2663(t, v1, victim)
			at := "uploads/" + planted.UploadID + "/" + victim
			if tc.atKey {
				e.putObject(t, at, "cargoship-test 2663: the planted chunk\n")
			}
			url := "s3://" + e.bucket + "/uploads/" + planted.UploadID

			if tc.atKey {
				out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
				t.Log(out)
				require.NoError(t, err, out)
				assert.Contains(t, out, "may be another upload's", "delete says what it kept")
				keys := bucketKeys2663(t, e)
				assert.Contains(t, keys, victim, "the object at the prior key is another, and kept")
				assert.NotContains(t, keys, at, "the chunk at its key is deleted")
				return
			}
			before := bucketKeys2663(t, e)
			for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
				t.Log(out)
				require.Error(t, err, "%v:\n%s", args, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+victim, "%v: it names the object", args)
				assert.ErrorContains(t, err, "--allow-outside-objects", "%v", args)
				assert.Equal(t, before, bucketKeys2663(t, e), "%v: nothing deleted", args)
			}

			// The flag takes it, as it takes an object the manifest names in
			// no upload's root.
			out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-outside-objects")
			t.Log(out)
			require.NoError(t, err, out)
			assert.NotContains(t, bucketKeys2663(t, e), victim, "deleted with consent")
		})
	}
}
