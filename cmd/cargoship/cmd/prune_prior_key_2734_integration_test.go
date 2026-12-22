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

// bucketKeys2734 lists every object key of the emulator's bucket.
func bucketKeys2734(t *testing.T, e *uploadEmulator) []string {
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

// rootVersions2734 returns the versions synced to the bucket root, oldest
// first.
func rootVersions2734(t *testing.T, e *uploadEmulator) []*manifest.Manifest {
	t.Helper()
	var ms []*manifest.Manifest
	for _, k := range bucketKeys2734(t, e) {
		id, name, ok := strings.Cut(strings.TrimPrefix(k, "uploads/"), "/")
		if !ok || name != manifest.ManifestFileNameGZ || !strings.HasPrefix(k, "uploads/") {
			continue
		}
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, "", id)
		require.NoError(t, err)
		ms = append(ms, m)
	}
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	return ms
}

// plantPriorKey2734 stores, as anyone who may PutObject in the bucket can, a
// version of v1's dataset at the bucket root, older than v1, whose first
// chunk's prior key (#1637) is victim: it claims format 2.0, which a writer
// before #1637 wrote, and the bucket "uploads/<its id>", and names that
// chunk "uploads/<its id>/<victim>". Its key is in the version's own root,
// and the resolution before #1637 stripped that bucket from it. It returns
// the planted version.
func (e *uploadEmulator) plantPriorKey2734(t *testing.T, v1 *manifest.Manifest, victim string) *manifest.Manifest {
	t.Helper()
	p := *v1
	p.UploadID = "20200101-0000000000002734"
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

// TestPrune_RefusesAPriorKeyOutsideThePrunedRoots pins #2734. Prune deleted
// a chunk's prior key (#1637), where a writer before #1637 may have stored
// the chunk, whenever the object is at none of its other keys and no
// upload's manifest is stored in a root it is in (deletablePriors): a
// weaker rule than the one it applies to the pruned versions' own keys
// (#2662, #2732). A version planted at the bucket root that claims format
// 2.0 and the bucket "uploads/<its id>", with a chunk at
// "uploads/<its id>/<key>", has the prior key <key>, any object of the
// bucket, and prune deleted it with the version. Now a prior key outside
// the pruned versions' roots is judged as their own keys there are: prune
// refuses, exit 1, in a dry run too, with nothing changed, unless
// --allow-outside-objects, which never deletes another upload's. Where the
// chunk is at its key, the object at the prior key is another, which prune
// keeps as before, and it prunes the rest.
func TestPrune_RefusesAPriorKeyOutsideThePrunedRoots(t *testing.T) {
	const line = "cargoship-test 2734 prune ......................................\n"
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
			touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
			require.NoError(t, e.sync(t, src, ""))
			vs := rootVersions2734(t, e)
			require.Len(t, vs, 2)
			v1 := vs[0]
			require.NotEmpty(t, v1.Chunks, "v1 must be chunked")
			const victim = "notes/2734.txt"
			e.putObject(t, victim, "cargoship-test 2734: an object of the bucket no manifest here names\n")
			planted := e.plantPriorKey2734(t, v1, victim)
			if tc.atKey {
				e.putObject(t, "uploads/"+planted.UploadID+"/"+victim, "cargoship-test 2734: the planted chunk\n")
			}
			base := "s3://" + e.bucket + "/"

			if tc.atKey {
				out, err := runOut(t, NewDatasetCmd(), "prune", base, "--dataset-id", v1.DatasetID, "--keep-last", "1",
					"--force", "--region", testRegion)
				t.Log(out)
				require.NoError(t, err, out)
				assert.Contains(t, out, "may be another upload's", "prune says what it kept")
				assert.Contains(t, bucketKeys2734(t, e), victim, "the object at the prior key is another, and kept")
				return
			}
			before := bucketKeys2734(t, e)
			for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
				out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", base, "--dataset-id", v1.DatasetID,
					"--keep-last", "1", "--region", testRegion}, args...)...)
				t.Log(out)
				require.Error(t, err, "%v:\n%s", args, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+victim+", the key a release before #1637 read", "%v",
					args)
				assert.ErrorContains(t, err, planted.UploadID, "%v: the version that names it", args)
				assert.ErrorContains(t, err, "--allow-outside-objects", "%v", args)
				assert.Equal(t, before, bucketKeys2734(t, e), "%v: nothing written or deleted", args)
			}
			assert.Contains(t, bucketKeys2734(t, e), victim, "the object at the prior key survives")

			// The flag takes it, as it takes an object a pruned version names
			// in no upload's root, and the dry run says so.
			out, err := runOut(t, NewDatasetCmd(), "prune", base, "--dataset-id", v1.DatasetID, "--keep-last", "1",
				"--dry-run", "--allow-outside-objects", "--region", testRegion)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Outside: 1 object(s)")
			assert.Contains(t, out, "s3://"+e.bucket+"/"+victim)
			assert.Equal(t, before, bucketKeys2734(t, e), "a dry run changes nothing")
		})
	}
}
