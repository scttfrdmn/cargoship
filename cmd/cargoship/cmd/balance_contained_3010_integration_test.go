//go:build integration

package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// upload3010 uploads files, by name and size, chunked over shards, under
// prefix, and returns the upload's ID.
func (e *uploadEmulator) upload3010(t *testing.T, prefix string, shards int, files map[string]int) string {
	t.Helper()
	want := map[string]string{}
	for name, size := range files {
		want[name] = randomText(t, size)
	}
	_, err := e.upload(t, writeSourceTree(t, want), prefix, "--direct-upload=false", "--shard-count", fmt.Sprint(shards))
	require.NoError(t, err)
	return uploadIDFromKeys(t, prefix, e.keys(t, prefix))
}

// twoFiles3010 is the upload the #3010 tests balance: two files over four
// shards, one chunk in shard 0, which a balance moves both files out of, so
// it vacates the chunk.
var twoFiles3010 = map[string]int{"a0.dat": 40000, "a1.dat": 40000}

// plant3010 adds to the stored manifest of upload id under prefix the chunk
// of the upload other under otherPrefix, and its files, in id's shard 0,
// where id's own files are, each keyed by the chunk's full key, as anyone
// who may PutObject under the prefix can rewrite a plaintext manifest
// (#1505, #3010). The other upload's file is the smallest, which a balance
// moves first. It returns the chunk's key.
func (e *uploadEmulator) plant3010(t *testing.T, prefix, id, otherPrefix, other string) string {
	t.Helper()
	om := e.manifestOf(t, otherPrefix, other)
	require.Len(t, om.Chunks, 1, "%s is stored in one chunk", other)
	key := manifest.ResolveObjectKey(om.Prefix, om.Bucket, om.Chunks[0].S3Key)
	m := e.manifestOf(t, prefix, id)
	require.Len(t, m.Chunks, 1, "%s is stored in one chunk", id)
	require.Zero(t, m.Chunks[0].ShardID, "in shard 0")
	c := om.Chunks[0]
	c.ID, c.ShardID, c.S3Key = 900, 0, key
	m.Chunks = append(m.Chunks, c)
	for _, f := range om.Files {
		f.ChunkID, f.ShardID, f.S3Key = 900, 0, key
		m.Files = append(m.Files, f)
	}
	m.TotalChunks, m.TotalFiles = len(m.Chunks), int64(len(m.Files))
	m.RecomputeShardStats()
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	return key
}

// stored3010 reports whether the emulator stores key.
func (e *uploadEmulator) stored3010(t *testing.T, key string) bool {
	t.Helper()
	_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	if err != nil {
		require.True(t, manifest.IsNotFound(err), "HEAD %s: %v", key, err)
		return false
	}
	return true
}

// TestBalance_RefusesAKeyOutsideTheUploadsRoots pins #3010. A manifest that
// names, as its own, a chunk outside its upload's roots, another dataset's
// at a deeper prefix, had balance --execute move that chunk's files into the
// upload and delete it, exit 0: the other dataset could no longer be
// restored. It refuses before it plans, names the key, and says how to tell
// the manifest is genuine; the dry run says --execute would refuse.
func TestBalance_RefusesAKeyOutsideTheUploadsRoots(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-contained-3010"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	c := e.upload3010(t, prefix+"/sub", 1, map[string]int{"c.dat": 1000})
	planted := e.plant3010(t, prefix, a, prefix+"/sub", c)
	require.True(t, strings.HasPrefix(planted, prefix+"/sub/uploads/"+c+"/"), planted)
	before := e.keys(t, prefix)
	url := "s3://" + e.bucket + "/" + planted

	out, err := e.balance(t, prefix, a, nil, "--dry-run", "--threshold", "1.01")
	assert.Error(t, err, out)
	assert.Contains(t, out, "This balance --execute would be REFUSED")
	assert.Contains(t, out, url, "the dry run names the key")

	out, err = e.balance(t, prefix, a, nil, "--execute", "--yes", "--threshold", "1.01")
	assert.True(t, e.stored3010(t, planted), "the other dataset's chunk is where it was:\n%s", out)
	assert.Equal(t, before, e.keys(t, prefix), "nothing was written or deleted")
	assert.NotContains(t, out, "Files moved")
	require.Error(t, err, out)
	msg := err.Error()
	t.Log(msg)
	assert.Contains(t, msg, "refusing to balance upload "+a+", so nothing was read or written")
	assert.Contains(t, msg, url, "the refusal names the key")
	assert.Contains(t, msg, "s3://"+e.bucket+"/"+prefix+"/sub/uploads/"+c+"/", "and the upload root it is in")
	assert.Contains(t, msg, "head-object", "and how to tell whether the manifest is genuine")
}

// TestBalance_RefusesAKeyInANestedUploadsRoot pins #3010's nested variant:
// a chunk in the root of an upload stored inside this upload's own root,
// whose manifest is stored there, is under this upload's root, so its key
// names this upload, and the manifests a balance lists before it deletes
// what it vacated are those under the prefix, not that one. The balance
// moved that chunk's files and deleted it. It refuses before it plans: the
// key's root holds another upload's manifest (manifest.StoredUploads.Holding).
func TestBalance_RefusesAKeyInANestedUploadsRoot(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-nested-3010"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	inner := prefix + "/uploads/" + a + "/x"
	b := e.upload3010(t, inner, 1, map[string]int{"b.dat": 1000})
	planted := e.plant3010(t, prefix, a, inner, b)
	before := e.keys(t, prefix)
	root := "s3://" + e.bucket + "/" + inner + "/uploads/" + b + "/"

	out, err := e.balance(t, prefix, a, nil, "--dry-run", "--threshold", "1.01")
	assert.Error(t, err, out)
	assert.Contains(t, out, "This balance --execute would be REFUSED")
	assert.Contains(t, out, root)

	out, err = e.balance(t, prefix, a, nil, "--execute", "--yes", "--threshold", "1.01")
	t.Log(out, err)
	assert.True(t, e.stored3010(t, planted), "the nested upload's chunk is where it was:\n%s", out)
	assert.Equal(t, before, e.keys(t, prefix), "nothing was written or deleted")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+planted)
	assert.Contains(t, err.Error(), root, "the refusal names the root whose manifest is stored there")
}

// TestBalance_KeepsAVacatedChunkInANestedRoot pins #3010's nested check: a
// nested upload root that holds a chunk but no manifest yet, as an upload
// still storing its first chunks does, is no root StoredUploads.Holding
// finds. The balance moves the file the manifest names there, and before it
// deletes what it vacated looks for what CargoShip writes in an upload root
// nested in its own (nestedUploads, #2877): that chunk stays, and is named,
// and the upload's own vacated chunk is deleted.
func TestBalance_KeepsAVacatedChunkInANestedRoot(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-nested-kept-3010"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	inner := prefix + "/uploads/" + a + "/x"
	b := e.upload3010(t, inner, 1, map[string]int{"b.dat": 1000})
	planted := e.plant3010(t, prefix, a, inner, b)
	for _, k := range e.keys(t, inner+"/uploads/"+b) {
		if manifest.IsManifestObjectName(k[strings.LastIndex(k, "/")+1:]) {
			deleteKeys(t, e, k)
		}
	}
	own := e.manifestOf(t, prefix, a)

	out, err := e.balance(t, prefix, a, nil, "--execute", "--yes", "--threshold", "1.01")
	t.Log(out)
	require.NoError(t, err, out)
	requireMovedFiles(t, out)
	assert.True(t, e.stored3010(t, planted), "the nested root's chunk is kept:\n%s", out)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+inner+"/uploads/"+b+"/", "the root it is in is named")
	assert.Contains(t, out, "s3://"+e.bucket+"/"+planted, "and so is the chunk kept")
	after := e.manifestOf(t, prefix, a)
	var vacated []string
	for _, c := range own.Chunks {
		k := manifest.ResolveObjectKey(own.Prefix, own.Bucket, c.S3Key)
		if k != planted && !slices.ContainsFunc(after.Chunks, func(n manifest.ChunkEntry) bool { return n.S3Key == c.S3Key }) {
			vacated = append(vacated, k)
		}
	}
	require.NotEmpty(t, vacated, "the balance vacated a chunk of the upload's own:\n%s", out)
	for _, k := range vacated {
		assert.False(t, e.stored3010(t, k), "the upload's own vacated chunk %s is deleted:\n%s", k, out)
	}
}

// TestBalance_StillDeletesItsOwnVacatedChunks: a balance whose manifest
// names only its own chunks, in its own root, moves its files and deletes
// the chunks it vacates, as before #3010.
func TestBalance_StillDeletesItsOwnVacatedChunks(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-own-3010"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	own := e.manifestOf(t, prefix, a)
	require.Len(t, own.Chunks, 1, "the upload is stored in one chunk")

	out, err := e.balance(t, prefix, a, nil, "--dry-run", "--threshold", "1.01")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "REFUSED")

	out, err = e.balance(t, prefix, a, nil, "--execute", "--yes", "--threshold", "1.01")
	require.NoError(t, err, out)
	requireMovedFiles(t, out)
	assert.NotContains(t, out, "Kept")
	after := e.manifestOf(t, prefix, a)
	var vacated []string
	for _, c := range own.Chunks {
		if !slices.ContainsFunc(after.Chunks, func(n manifest.ChunkEntry) bool { return n.S3Key == c.S3Key }) {
			vacated = append(vacated, manifest.ResolveObjectKey(own.Prefix, own.Bucket, c.S3Key))
		}
	}
	require.NotEmpty(t, vacated, "the balance vacated a chunk:\n%s", out)
	assert.Contains(t, out, fmt.Sprintf("Deleted %d of %d vacated chunk(s)", len(vacated), len(vacated)))
	for _, k := range vacated {
		assert.False(t, e.stored3010(t, k), "the vacated chunk %s is deleted:\n%s", k, out)
	}
	for _, c := range after.Chunks {
		assert.True(t, e.stored3010(t, manifest.ResolveObjectKey(after.Prefix, after.Bucket, c.S3Key)),
			"the chunk %s the manifest names is stored", c.S3Key)
	}
}
