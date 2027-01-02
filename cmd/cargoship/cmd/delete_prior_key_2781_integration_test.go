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

// plant2781 is the #2781 layout (plantNaming2781): a dataset at base whose
// first version a prune compacted, so that version's root,
// base/uploads/<P>/, holds data the compaction names and no manifest, and a
// version stored under base/uploads that names victim, in P's root.
type plant2781 struct {
	base, prefix, victim string
	up                   []*manifest.Manifest // the dataset at base, oldest first
	planted              *manifest.Manifest
}

// line2781 is the line the files of plant2781's datasets repeat.
const line2781 = "cargoship-test 2781 delete .....................................\n"

// plantNaming2781 is the #2781 review, round 1 layout: the dataset at base
// of plant2781, whose first version a prune compacted, and the one version
// of a dataset synced under base/uploads, stored again naming as its first
// chunk victim, a chunk of that first version, which the compaction names in
// its root, base/uploads/<P>/, which holds no manifest. It returns the
// layout, planted being the version stored again.
func (e *uploadEmulator) plantNaming2781(t *testing.T, base string) plant2781 {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("upper "+line2781, 6)})
	require.NoError(t, e.sync(t, src, base))
	touchFile(t, src, "b.bin", bigFile("upper b "+line2781, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, base))
	up := deletionTestVersions(t, e, base)
	require.Len(t, up, 2)
	require.NotEmpty(t, up[0].Chunks, "the first version must be chunked")
	victim := manifest.NewObjectKeys(up[0], base).Key(up[0].Chunks[0].S3Key)
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+base, "--dataset-id", up[1].DatasetID,
		"--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+up[1].UploadID, "the first version is merged into the second")
	require.Contains(t, e.keys(t, base), victim, "the compaction keeps the first version's chunk")
	_, err = manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, base, up[0].UploadID)
	require.True(t, manifest.IsNotFound(err), "the first version's manifest is gone: %v", err)

	prefix := base + "/uploads"
	src = writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line2781, 6)})
	require.NoError(t, e.sync(t, src, prefix))
	ms := deletionTestVersions(t, e, prefix)
	require.Len(t, ms, 1)
	p := *ms[0]
	require.NotEmpty(t, p.Chunks, "v1 must be chunked")
	was := p.Chunks[0].S3Key
	p.Chunks = slices.Clone(p.Chunks)
	p.Chunks[0].S3Key = victim
	p.Files = slices.Clone(p.Files)
	for i := range p.Files {
		if p.Files[i].S3Key == was {
			p.Files[i].S3Key = victim
		}
	}
	p.Shards = slices.Clone(p.Shards)
	for i := range p.Shards {
		p.Shards[i].ChunkKeys = slices.Clone(p.Shards[i].ChunkKeys)
		for j, k := range p.Shards[i].ChunkKeys {
			if k == was {
				p.Shards[i].ChunkKeys[j] = victim
			}
		}
	}
	require.Equal(t, victim, manifest.NewObjectKeys(&p, prefix).Key(victim), "the plant names the victim at its key")
	body, err := p.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, p.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
	return plant2781{base: base, prefix: prefix, victim: victim, up: up, planted: &p}
}

// TestDelete_KeepsAnObjectItNamesInAnotherDatasetsRoot pins the #2781
// review, round 1: judgeOutside took, with --allow-outside-objects, any
// object a manifest names outside the upload's own roots whose root holds
// no manifest. A version under base/uploads stored again naming a chunk of
// the dataset at base in the root of its version a prune compacted, which
// holds that dataset's data and no manifest, had `delete
// --allow-outside-objects --yes` delete it, exit 0, and the dataset at base
// no longer restored. Delete deleted no object in an upload root other than
// the upload's own, flag or not, and listed it as Not deleted, with its
// root. #3168: the version under base/uploads names the chunk at a key that
// isn't a chunk key of its own prefix, a form no release since v0.58.0
// records, so it is refused as it is read, flag or not: nothing is deleted,
// and the dataset at base restores.
func TestDelete_KeepsAnObjectItNamesInAnotherDatasetsRoot(t *testing.T) {
	for _, args := range [][]string{nil, {"--allow-outside-objects"}} {
		name := "without the flag"
		if args != nil {
			name = "with the flag"
		}
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			c := e.plantNaming2781(t, "n2781")
			url := "s3://" + e.bucket + "/" + manifest.UploadKey(c.prefix, c.planted.UploadID, "")
			url = strings.TrimSuffix(url, "/")

			before := e.keys(t, c.base)
			out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion, "--yes"}, args...)...)
			t.Log(out)
			require.Error(t, err, "the planted version is refused as it is read:\n%s", out)
			assert.Equal(t, ExitError, ExitCode(err), out)
			assert.Contains(t, err.Error(), "the manifest is refused (#3168)")
			assert.Equal(t, before, e.keys(t, c.base), "nothing is deleted")
			restoresAll(t, "s3://"+e.bucket+"/"+c.base, map[string]string{
				"a.bin": bigFile("upper "+line2781, 6),
				"b.bin": bigFile("upper b "+line2781, 6),
			}, "--dataset-id", c.up[1].DatasetID)
		})
	}
}
