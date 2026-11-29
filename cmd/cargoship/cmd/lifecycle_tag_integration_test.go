//go:build integration

package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// tags returns an object's tag set as a map.
func (e *uploadEmulator) tags(t *testing.T, key string) map[string]string {
	t.Helper()
	out, err := e.s3.GetObjectTagging(context.Background(), &s3.GetObjectTaggingInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err, "GetObjectTagging %s", key)
	m := make(map[string]string, len(out.TagSet))
	for _, tag := range out.TagSet {
		m[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	return m
}

// setTags replaces an object's tag set; an empty set removes every tag.
func (e *uploadEmulator) setTags(t *testing.T, key string, kv map[string]string) {
	t.Helper()
	set := []types.Tag{}
	for k, v := range kv {
		set = append(set, types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err := e.s3.PutObjectTagging(context.Background(), &s3.PutObjectTaggingInput{
		Bucket: aws.String(e.bucket), Key: aws.String(key), Tagging: &types.Tagging{TagSet: set},
	})
	require.NoError(t, err)
}

// tagExisting runs `cargoship lifecycle tag-existing s3://bucket/prefix ARGS...`.
func (e *uploadEmulator) tagExisting(t *testing.T, prefix string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewLifecycleCmd()
	c.SetArgs(append([]string{"tag-existing", "s3://" + e.bucket + "/" + prefix, "--region", testRegion}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.Execute()
	return out.String(), err
}

// splitKeys separates manifest objects from data objects.
func splitKeys(keys []string) (manifests, data []string) {
	for _, k := range keys {
		parts := strings.Split(k, "/")
		n := len(parts)
		if n >= 3 && parts[n-3] == "uploads" && strings.HasPrefix(parts[n-1], "manifest.") {
			manifests = append(manifests, k)
		} else {
			data = append(data, k)
		}
	}
	return manifests, data
}

// TestLifecycle_TagExisting pins #1077 end to end. `cargoship upload` must tag
// every data object (direct-mode objects and packed chunks) with the chunk tag
// the lifecycle templates select on, and never a manifest. For archives uploaded
// before the tag existed, `lifecycle tag-existing` tags exactly the objects the
// manifests reference: a dry run changes nothing, a real run merges the tag into
// any existing tags and leaves manifests alone, and a second run is a no-op.
func TestLifecycle_TagExisting(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	prefix := "tag-existing"
	src := writeSourceTree(t, map[string]string{
		"a.txt":     "cargoship-test tag a\n",
		"sub/b.txt": "cargoship-test tag b\n",
	})
	// A direct-mode upload, and a packed upload with an encrypted manifest (which
	// tag-existing must decrypt to find its chunks).
	_, err := e.upload(t, src, prefix, "--force-direct-upload")
	require.NoError(t, err)
	_, err = e.upload(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err)

	manifests, data := splitKeys(e.keys(t, prefix))
	require.Len(t, manifests, 2, "one manifest per upload")
	var chunks, direct int
	for _, k := range data {
		if strings.Contains(k, "/shard-") {
			chunks++
		} else {
			direct++
		}
	}
	require.Positive(t, chunks, "the packed upload must have written chunks: %v", data)
	require.Equal(t, 2, direct, "the direct upload must have written one object per file: %v", data)

	// What upload writes now.
	for _, k := range data {
		assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, k)[lifecycle.ChunkTagKey], "upload must tag data object %s", k)
	}
	for _, k := range manifests {
		assert.NotContains(t, e.tags(t, k), lifecycle.ChunkTagKey, "upload must never tag manifest %s", k)
	}

	// Make it a pre-v0.44.0 archive: no chunk tags. One data object and one
	// manifest carry someone else's tag, which must survive.
	for _, k := range append(append([]string{}, manifests...), data...) {
		e.setTags(t, k, nil)
	}
	e.setTags(t, data[0], map[string]string{"team": "genomics"})
	e.setTags(t, manifests[0], map[string]string{"team": "genomics"})

	out, err := e.tagExisting(t, prefix, "--dry-run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "would tag")
	for _, k := range data {
		assert.NotContains(t, e.tags(t, k), lifecycle.ChunkTagKey, "--dry-run must not tag %s", k)
	}

	out, err = e.tagExisting(t, prefix)
	require.NoError(t, err, out)
	for _, k := range data {
		assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, k)[lifecycle.ChunkTagKey], "tag-existing must tag %s", k)
	}
	assert.Equal(t, "genomics", e.tags(t, data[0])["team"], "an existing tag must be kept")
	assert.Equal(t, map[string]string{"team": "genomics"}, e.tags(t, manifests[0]), "a manifest must not be tagged")
	assert.Empty(t, e.tags(t, manifests[1]), "a manifest must not be tagged")

	out, err = e.tagExisting(t, prefix, "--json")
	require.NoError(t, err, out)
	assert.Contains(t, out, `"tagged": 0`, "a second run tags nothing")
	assert.Contains(t, out, `"uploads": 2`)
}

// TestLifecycle_TagExistingResolvesAgainstTheReadPrefix: a moved archive's
// manifest still records its original prefix. tag-existing resolves chunk keys
// against the prefix it read the manifest from, as restore does (#1032).
func TestLifecycle_TagExistingResolvesAgainstTheReadPrefix(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	put := func(key string, body []byte) {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key), Body: bytes.NewReader(body)})
		require.NoError(t, err)
	}
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-1", Bucket: e.bucket, Prefix: "orig",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "uploads/u-1/shard-0/chunk-0.tar.zst"}}}
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	put("moved/uploads/u-1/manifest.json.gz", body)
	put("moved/uploads/u-1/shard-0/chunk-0.tar.zst", []byte("cargoship-test chunk"))

	out, err := e.tagExisting(t, "moved")
	require.NoError(t, err, out)
	assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, "moved/uploads/u-1/shard-0/chunk-0.tar.zst")[lifecycle.ChunkTagKey])
	assert.Empty(t, e.tags(t, "moved/uploads/u-1/manifest.json.gz"))
}

// TestLifecycle_TagExistingFailsLoudly: a chunk the manifest references but
// can't be tagged (here, missing) and a manifest that can't be read both make
// the command exit non-zero, after tagging everything it could.
func TestLifecycle_TagExistingFailsLoudly(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	put := func(key string, body []byte) {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key), Body: bytes.NewReader(body)})
		require.NoError(t, err)
	}
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-1", Bucket: e.bucket, Prefix: "broken",
		Chunks: []manifest.ChunkEntry{
			{ID: 0, S3Key: "uploads/u-1/shard-0/chunk-0.tar.zst"},
			{ID: 1, S3Key: "uploads/u-1/shard-0/chunk-1.tar.zst"}, // never written
		}}
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	put("broken/uploads/u-1/shard-0/chunk-0.tar.zst", []byte("cargoship-test chunk"))

	out, err := e.tagExisting(t, "broken")
	require.Error(t, err, "a chunk that can't be tagged must fail the command")
	assert.Contains(t, err.Error(), "1 of 2")
	assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, "broken/uploads/u-1/shard-0/chunk-0.tar.zst")[lifecycle.ChunkTagKey],
		"the chunks that could be tagged are, output: %s", out)

	put("broken/uploads/u-2/manifest.json.gz", []byte("not gzip at all"))
	_, err = e.tagExisting(t, "broken")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "u-2", "an unreadable manifest must be named")
}
