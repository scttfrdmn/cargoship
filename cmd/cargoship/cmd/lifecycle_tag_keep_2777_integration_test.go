//go:build integration

package cmd

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// storeManifest2777 stores m as its upload's manifest under the prefix it
// records.
func (e *uploadEmulator) storeManifest2777(t *testing.T, m *manifest.Manifest) {
	t.Helper()
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
}

// nameAnotherChunk2777 adds to m a chunk entry like its first, at key.
func nameAnotherChunk2777(m *manifest.Manifest, key string) {
	c := m.Chunks[0]
	for _, o := range m.Chunks {
		c.ID = max(c.ID, o.ID+1)
	}
	c.S3Key = key
	m.Chunks = append(m.Chunks, c)
}

// TestTagExisting_TagsTheRestWhenAManifestCantBeRead pins the #2777 review,
// round 2, finding 1: a version whose manifest names a chunk in the root of
// an earlier version whose manifest can't be read (an unavailable key, or a
// corrupt object) refused the whole run, so nothing was tagged, where
// v0.54.0 tagged the readable version's objects. Each object is judged on
// its own now: the one in the unreadable version's root is kept, the rest
// are tagged, and the run exits 1.
func TestTagExisting_TagsTheRestWhenAManifestCantBeRead(t *testing.T) {
	const line = "cargoship-test 2777 tag-existing unreadable ......................\n"
	e := newUploadEmulator(t)
	const prefix = "unread2777"
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.CreatedAt.Compare(b.CreatedAt) })
	v1, v2 := ms[0], ms[1]
	require.NotEmpty(t, v1.Chunks, "v1 must be chunked")
	require.NotEmpty(t, v2.Chunks, "v2 must be chunked")

	// v2 names v1's chunk too, and v1's manifest can't be read.
	nameAnotherChunk2777(v2, v1.Chunks[0].S3Key)
	e.storeManifest2777(t, v2)
	held := manifest.ResolveObjectKey(prefix, e.bucket, v1.Chunks[0].S3Key)
	e.putObject(t, manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ),
		"cargoship-test 2777: not a manifest\n")

	out, err := e.tagExisting(t, prefix)
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Empty(t, e.tags(t, held)[lifecycle.ChunkTagKey], "v1's chunk must not be tagged:\n%s", out)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+held+", named by upload "+v2.UploadID)
	assert.Contains(t, out, "whose manifest can't be read")
	n := 0
	for _, o := range dataObjectKeys([]*manifest.Manifest{v2}, prefix) {
		if o.key == held {
			continue
		}
		n++
		assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, o.key)[lifecycle.ChunkTagKey], "v2's %s must be tagged:\n%s",
			o.key, out)
	}
	assert.Positive(t, n, "v2 names objects of its own")
	assert.ErrorContains(t, err, "kept untagged")
	assert.ErrorContains(t, err, "could not be read")
}

// TestTagExisting_KeepsTheChunkOfAnUploadStillStoring pins the #2777 review,
// round 2, finding 2: an object in the uploads/<id>/ of an upload of the
// prefix whose root holds no manifest was tagged as a pruned ancestor's,
// with no flag, so a manifest planted while an upload is storing, before it
// saves its first manifest (#1691), had that upload's chunk tagged. It is
// kept now, with --allow-outside-objects too, unless a manifest that names it
// records a compaction; the rest are tagged, and the run exits 1.
func TestTagExisting_KeepsTheChunkOfAnUploadStillStoring(t *testing.T) {
	const line = "cargoship-test 2777 tag-existing storing .........................\n"
	e := newUploadEmulator(t)
	const prefix = "storing2777"
	require.NoError(t, e.sync(t, writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)}), prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	require.NotEmpty(t, m.Chunks, "the upload must be chunked")
	const storing = "20991231-0000000000002777"
	victim := prefix + "/uploads/" + storing + "/shard-0/chunk-0.tar.zst"
	e.putObject(t, victim, "cargoship-test 2777: a chunk of an upload still storing, which has saved no manifest yet\n")
	nameAnotherChunk2777(m, "uploads/"+storing+"/shard-0/chunk-0.tar.zst")
	e.storeManifest2777(t, m)

	for _, args := range [][]string{{"--dry-run"}, nil, {"--allow-outside-objects"}} {
		out, err := e.tagExisting(t, prefix, args...)
		t.Log(out)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.Empty(t, e.tags(t, victim)[lifecycle.ChunkTagKey], "%v: the storing upload's chunk must not be tagged:\n%s",
			args, out)
		assert.Contains(t, out, "holds no manifest yet", "%v", args)
		assert.ErrorContains(t, err, "the first \"s3://"+e.bucket+"/"+victim+"\"", "%v", args)
	}
	for _, o := range dataObjectKeys([]*manifest.Manifest{m}, prefix) {
		if o.key != victim {
			assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, o.key)[lifecycle.ChunkTagKey], "%s must be tagged", o.key)
		}
	}
}
