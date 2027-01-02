//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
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
// resolution before #1637 strips that bucket from it. It is stored as such a
// writer stored it (putRawManifest2663), with no format floor (#3166). It
// returns the planted version.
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
	e.putRawManifest2663(t, &p)
	return &p
}

// putRawManifest2663 stores m, gzipped, at the bucket root as upload
// m.UploadID's manifest, as a writer of the format version it claims stored
// it: with no required or format features, and so no format floor (#3166).
func (e *uploadEmulator) putRawManifest2663(t *testing.T, m *manifest.Manifest) {
	t.Helper()
	old := *m
	old.RequiredFeatures, old.FormatFeatures = nil, nil
	data, err := json.Marshal(&old)
	require.NoError(t, err)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err = zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey("", m.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(buf.Bytes())})
	require.NoError(t, err)
}

// TestDelete_RefusesAPriorKeyOutsideItsRoots pins delete's half of #2734
// (#2762 review, for #2663's B8). Delete deleted a chunk's prior key
// (#1637), where a writer before #1637 may have stored the chunk, when the
// object was at none of its other keys and no upload's manifest was stored
// in a root it was in (deletablePriors). A version planted at the bucket
// root that claims format 2.0 and the bucket "uploads/<its id>", with a
// chunk at "uploads/<its id>/<key>", had the prior key <key>, any object of
// the bucket, and its delete deleted that object.
//
// Since the format floor (#3166) no such manifest is read: it carries no
// floor, so delete of it refuses, exit 1, with the floor's one message, in
// a dry run, with --yes and with --allow-outside-objects, and deletes
// nothing, with the planted chunk at its key or not.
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
			if tc.atKey {
				e.putObject(t, "uploads/"+planted.UploadID+"/"+victim, "cargoship-test 2663: the planted chunk\n")
			}
			url := "s3://" + e.bucket + "/uploads/" + planted.UploadID

			before := bucketKeys2663(t, e)
			for _, args := range [][]string{{"--dry-run"}, {"--yes"}, {"--yes", "--allow-outside-objects"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
				t.Log(out)
				require.Error(t, err, "%v:\n%s", args, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				assert.ErrorContains(t, err, floor.Message, "%v", args)
				assert.Equal(t, before, bucketKeys2663(t, e), "%v: nothing deleted", args)
			}
			assert.Contains(t, bucketKeys2663(t, e), victim, "the object at the prior key survives")
		})
	}
}
