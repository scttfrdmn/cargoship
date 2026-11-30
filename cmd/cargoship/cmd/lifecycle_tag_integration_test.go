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

// sync runs `cargoship sync SRC s3://bucket/prefix ARGS...` in-process.
func (e *uploadEmulator) sync(t *testing.T, src, prefix string, args ...string) error {
	t.Helper()
	var out bytes.Buffer
	c := NewSyncCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	return c.Execute()
}

// uploadArchive writes two uploads under prefix: a direct-mode one and a packed
// one with an encrypted manifest. It returns the manifest and data object keys.
func (e *uploadEmulator) uploadArchive(t *testing.T, prefix string, args ...string) (manifests, data []string) {
	t.Helper()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt":     "cargoship-test tag a\n",
		"sub/b.txt": "cargoship-test tag b\n",
	})
	_, err := e.upload(t, src, prefix, append([]string{"--force-direct-upload"}, args...)...)
	require.NoError(t, err)
	_, err = e.upload(t, src, prefix, append([]string{"--kms-key-id", key, "--encrypt-manifest"}, args...)...)
	require.NoError(t, err)

	manifests, data = splitKeys(e.keys(t, prefix))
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
	return manifests, data
}

// TestUpload_TagChunksIsOptIn pins the CLI side of #1077. A tagged PUT needs
// s3:PutObjectTagging, so a default upload or sync must write no tag at all (a
// backup under a PutObject-only policy keeps working). --tag-chunks tags every
// data object, direct and packed, and never a manifest.
func TestUpload_TagChunksIsOptIn(t *testing.T) {
	e := newUploadEmulator(t)

	manifests, data := e.uploadArchive(t, "default")
	for _, k := range append(append([]string{}, manifests...), data...) {
		assert.Empty(t, e.tags(t, k), "a default upload must not tag %s", k)
	}

	manifests, data = e.uploadArchive(t, "opted-in", "--tag-chunks")
	for _, k := range data {
		assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, k)[lifecycle.ChunkTagKey], "--tag-chunks must tag data object %s", k)
	}
	for _, k := range manifests {
		assert.Empty(t, e.tags(t, k), "--tag-chunks must never tag manifest %s", k)
	}

	src := writeSourceTree(t, map[string]string{"c.txt": "cargoship-test sync c\n"})
	require.NoError(t, e.sync(t, src, "sync-default"))
	for _, k := range e.keys(t, "sync-default") {
		assert.Empty(t, e.tags(t, k), "a default sync must not tag %s", k)
	}
	require.NoError(t, e.sync(t, src, "sync-opted-in", "--tag-chunks"))
	sm, sd := splitKeys(e.keys(t, "sync-opted-in"))
	require.NotEmpty(t, sd)
	for _, k := range sd {
		assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, k)[lifecycle.ChunkTagKey], "sync --tag-chunks must tag %s", k)
	}
	for _, k := range sm {
		assert.Empty(t, e.tags(t, k), "sync --tag-chunks must never tag manifest %s", k)
	}

	ghostship := func(prefix string, extra ...string) {
		t.Helper()
		var out bytes.Buffer
		c := NewGhostshipCmd()
		c.SetArgs(append([]string{"run", src, "s3://" + e.bucket + "/" + prefix, "--writer-id", "w1", "--once", "--region", testRegion}, extra...))
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage = true
		require.NoError(t, c.Execute(), out.String())
	}
	ghostship("gs-default")
	for _, k := range e.keys(t, "gs-default") {
		assert.Empty(t, e.tags(t, k), "a default ghostship run must not tag %s", k)
	}
	ghostship("gs-opted-in", "--tag-chunks")
	gm, gd := splitKeys(e.keys(t, "gs-opted-in"))
	require.NotEmpty(t, gd)
	for _, k := range gd {
		if strings.HasSuffix(k, "/status.json") {
			continue // the fleet heartbeat is control, not archive data
		}
		assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, k)[lifecycle.ChunkTagKey], "ghostship run --tag-chunks must tag %s", k)
	}
	for _, k := range gm {
		assert.Empty(t, e.tags(t, k), "ghostship run --tag-chunks must never tag manifest %s", k)
	}
}

// TestLifecycle_TagExisting pins #1077 for archives uploaded without the tag
// (before v0.44.0, or without --tag-chunks): `lifecycle tag-existing` tags
// exactly the objects the manifests reference (decrypting an encrypted manifest
// to find them). A dry run changes nothing, a real run merges the tag into any
// existing tags and leaves manifests alone, and a second run is a no-op.
func TestLifecycle_TagExisting(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := "tag-existing"
	manifests, data := e.uploadArchive(t, prefix)

	// One data object and one manifest carry someone else's tag, which must
	// survive.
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
