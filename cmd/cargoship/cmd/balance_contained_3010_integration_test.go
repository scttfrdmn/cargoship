//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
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

// denyListing3010 has S3 refuse each listing of exactly prefix, as a role
// whose s3:ListBucket doesn't cover it is refused.
func denyListing3010(t *testing.T, prefix string) {
	t.Helper()
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		q := r.URL.Query()
		if r.Method != http.MethodGet || !q.Has("list-type") || q.Get("prefix") != prefix {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>Access Denied</Message></Error>`))
		return true
	})
}

// refusedPlant3010 requires that a dry run and --execute of a balance of
// upload a under prefix, whose manifest plant3010 rewrote to name planted,
// another upload's chunk, as its own, are refused, with nothing written or
// deleted and the chunk where it was. Since #3168 FromJSON refuses such a
// manifest (D1): its key isn't a chunk key of the upload's prefix, as no
// release since v0.58.0 records one there, so the balance reads none of it.
func (e *uploadEmulator) refusedPlant3010(t *testing.T, prefix, a, planted string) {
	t.Helper()
	before := e.keys(t, prefix)
	out, err := e.balance(t, prefix, a, nil, "--dry-run", "--threshold", "1.01")
	assert.Error(t, err, out)

	out, err = e.balance(t, prefix, a, nil, "--execute", "--yes", "--threshold", "1.01")
	t.Log(out, err)
	assert.True(t, e.stored3010(t, planted), "the other upload's chunk is where it was:\n%s", out)
	assert.Equal(t, before, e.keys(t, prefix), "nothing was written or deleted")
	assert.NotContains(t, out, "Files moved")
	require.Error(t, err, out)
	assert.ErrorContains(t, err, planted, "the refusal names the key")
	assert.ErrorContains(t, err, "the manifest is refused (#3168)")
}

// TestBalance_RefusesAKeyOutsideTheUploadsRoots pins #3010. A manifest that
// names, as its own, a chunk outside its upload's roots, another dataset's
// at a deeper prefix, had balance --execute move that chunk's files into the
// upload and delete it, exit 0: the other dataset could no longer be
// restored. It is refused, with nothing written (refusedPlant3010).
func TestBalance_RefusesAKeyOutsideTheUploadsRoots(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-contained-3010"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	c := e.upload3010(t, prefix+"/sub", 1, map[string]int{"c.dat": 1000})
	planted := e.plant3010(t, prefix, a, prefix+"/sub", c)
	require.True(t, strings.HasPrefix(planted, prefix+"/sub/uploads/"+c+"/"), planted)
	e.refusedPlant3010(t, prefix, a, planted)
}

// TestBalance_RefusesAKeyInANestedUploadsRoot pins #3010's nested variant:
// a chunk in the root of an upload stored inside this upload's own root,
// whose manifest is stored there, is under this upload's root, so its key
// names this upload, and the manifests a balance lists before it deletes
// what it vacated are those under the prefix, not that one. The balance
// moved that chunk's files and deleted it. It is refused, with nothing
// written (refusedPlant3010).
func TestBalance_RefusesAKeyInANestedUploadsRoot(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-nested-3010"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	inner := prefix + "/uploads/" + a + "/x"
	b := e.upload3010(t, inner, 1, map[string]int{"b.dat": 1000})
	planted := e.plant3010(t, prefix, a, inner, b)
	e.refusedPlant3010(t, prefix, a, planted)
}

// TestBalance_RefusesAKeyInANestedRootThatHoldsNoManifestYet pins the #3010
// review, round 2, 2: a nested upload root that holds a chunk but no
// manifest yet, as an upload still storing its first chunks does, is no
// root StoredUploads.Holding finds. Round 1 left it to the look before the
// deletes, which kept the chunk; but --execute had by then written that
// upload's files into this one's new chunks, and stored this upload's
// manifest naming them. It is refused, with nothing written
// (refusedPlant3010).
func TestBalance_RefusesAKeyInANestedRootThatHoldsNoManifestYet(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-nested-unsaved-3010"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	inner := prefix + "/uploads/" + a + "/x"
	b := e.upload3010(t, inner, 1, map[string]int{"b.dat": 1000})
	planted := e.plant3010(t, prefix, a, inner, b)
	for _, k := range e.keys(t, inner+"/uploads/"+b) {
		if manifest.IsManifestObjectName(k[strings.LastIndex(k, "/")+1:]) {
			deleteKeys(t, e, k)
		}
	}
	e.refusedPlant3010(t, prefix, a, planted)
}

// TestBalance_RefusesWhatItCantList pins the #3010 review, round 2, 5: a
// balance that can't list where a chunk is, for another upload stored there,
// refuses, and says which prefixes s3:ListBucket must cover for it to run.
func TestBalance_RefusesWhatItCantList(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-unlisted-3010"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	before := e.keys(t, prefix)
	root := prefix + "/uploads/" + a + "/"
	denyListing3010(t, root)

	out, err := e.balance(t, prefix, a, nil, "--dry-run", "--threshold", "1.01")
	assert.Error(t, err, out)
	assert.Contains(t, out, "This balance --execute would be REFUSED")

	out, err = e.balance(t, prefix, a, nil, "--execute", "--yes", "--threshold", "1.01")
	t.Log(out, err)
	assert.Equal(t, before, e.keys(t, prefix), "nothing was written or deleted")
	require.Error(t, err, out)
	msg := err.Error()
	assert.Contains(t, msg, "refusing to balance upload "+a+", so nothing was read or written")
	assert.Contains(t, msg, "AccessDenied")
	assert.Contains(t, msg, "Allow s3:ListBucket on the prefix s3://"+e.bucket+"/"+root+
		", and those under it, and run the balance again")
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

// TestBalance_ReadsAChunkAtItsKeyWhateverItsPriorKeyHolds pins the #3010
// review, round 3, 3: round 2 refused a balance whenever another key a
// chunk may be read at was in another upload's root, though S3 held the
// chunk at its own key, the key the balance reads it at, so the other is
// never read. Under the prefix "uploads" the key before #1637 of a chunk a
// balance made is in the bucket root's uploads/<id>/, where the same upload
// copied there stores its manifest; v0.56.0 balanced the original, and so
// does this one, leaving the copy alone.
func TestBalance_ReadsAChunkAtItsKeyWhateverItsPriorKeyHolds(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, prior1637, 2, 16*1024, 4, "STANDARD")
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	at := e.rebalancedAtKey(t, m)
	copies := e.copyToRoot(t, id)
	require.True(t, e.stored3010(t, at), "the chunk is at its key")
	require.True(t, e.stored3010(t, strings.TrimPrefix(at, prior1637+"/")), "and its copy at its key before #1637")
	copied := map[string][]byte{}
	for _, k := range copies {
		copied[k] = e.object(t, k)
	}

	out, err := e.balance(t, prefix, id, nil, "--dry-run")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "REFUSED")
	out, err = e.balance(t, prefix, id, nil, "--execute")
	require.NoError(t, err, out)
	requireMovedFiles(t, out)
	assert.False(t, e.stored3010(t, at), "the chunk it vacated, read at its key, is deleted there:\n%s", out)
	assert.ElementsMatch(t, copies, e.keys(t, "uploads/"+id), "the bucket root's copy is left alone:\n%s", out)
	for k, body := range copied {
		assert.Equal(t, body, e.object(t, k), "%s is as it was", k)
	}
	out, err = runOut(t, NewVerifyCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--deep")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
}

// TestBalance_SaysHowToRemoveWhatItCouldntLookAt pins the #3010 review,
// round 3, 1: a balance that can't list its upload's root just before it
// deletes the chunks it vacated, for an upload stored inside it, keeps them,
// and said to run the balance again to have it delete them. That can't
// work: the deletes run once the rebalanced manifest is stored, and it no
// longer names them, so no balance after deletes them. It says how to check
// each, names each, and says to remove them by hand; and a balance after
// indeed leaves them.
func TestBalance_SaysHowToRemoveWhatItCouldntLookAt(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-backstop-3010"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	own := e.manifestOf(t, prefix, a)
	require.Len(t, own.Chunks, 1, "the upload is stored in one chunk")
	vacated := manifest.ResolveObjectKey(own.Prefix, own.Bucket, own.Chunks[0].S3Key)
	root := prefix + "/uploads/" + a + "/"
	var armed, stored atomic.Bool
	armed.Store(true)
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if !armed.Load() {
			return false
		}
		if r.Method == http.MethodPut && r.URL.Path == "/"+e.bucket+"/"+root+manifest.ManifestFileNameGZ {
			stored.Store(true)
			return false
		}
		q := r.URL.Query()
		if !stored.Load() || r.Method != http.MethodGet || !q.Has("list-type") || q.Get("prefix") != root {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>Access Denied</Message></Error>`))
		return true
	})

	out, err := e.balance(t, prefix, a, nil, "--execute", "--yes", "--threshold", "1.01")
	t.Log(out, err)
	require.NoError(t, err, out)
	require.True(t, stored.Load(), "the rebalanced manifest was stored")
	requireMovedFiles(t, out)
	assert.True(t, e.stored3010(t, vacated), "the vacated chunk is left in place:\n%s", out)
	for _, want := range []string{
		"Warning: unable to look for an upload stored inside this upload's root",
		"The rebalanced manifest no longer names them, so no balance after this one deletes them",
		"aws s3api head-object --bucket " + e.bucket + " --key " + vacated,
		"aws s3 ls --recursive s3://" + e.bucket + "/" + root,
		"remove each by hand",
		"- s3://" + e.bucket + "/" + vacated + "\n",
	} {
		assert.Contains(t, out, want)
	}
	assert.NotContains(t, out, "run the balance again")
	after := e.manifestOf(t, prefix, a)
	assert.False(t, slices.ContainsFunc(after.Chunks, func(c manifest.ChunkEntry) bool {
		return manifest.ResolveObjectKey(after.Prefix, after.Bucket, c.S3Key) == vacated
	}), "the rebalanced manifest no longer names it")

	armed.Store(false)
	out, err = e.balance(t, prefix, a, nil, "--execute", "--yes", "--threshold", "1.01")
	t.Log(out, err)
	assert.True(t, e.stored3010(t, vacated), "a balance after this one doesn't delete it either:\n%s", out)
	assert.NotContains(t, out, vacated, "nor names it")
}
