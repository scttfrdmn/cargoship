//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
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

// move3010 moves each object under from, a prefix that ends in a slash, to
// the key with to in its place.
func (e *uploadEmulator) move3010(t *testing.T, from, to string) {
	t.Helper()
	keys := e.keys(t, strings.TrimSuffix(from, "/")) // keys lists under its prefix and a slash
	require.NotEmpty(t, keys, "objects under %s to move", from)
	for _, k := range keys {
		e.put2141(t, to+strings.TrimPrefix(k, from), e.object(t, k))
		deleteKeys(t, e, k)
	}
}

// listsRun3010 runs each cargoship list command msg gives, as given (#3010
// review, round 2, 1): it gave cargoship list a dataset's prefix, which list
// refuses as a usage error, as it takes an upload's URL. A root that holds
// no final manifest fails the list, as msg says, but not as a usage error.
// It returns how many it ran.
func listsRun3010(t *testing.T, msg string, stored bool) int {
	t.Helper()
	cmds := regexp.MustCompile(`cargoship list (s3://\S+)`).FindAllStringSubmatch(msg, -1)
	for _, c := range cmds {
		out, err := runOut(t, NewListCmd(), c[1], "--region", testRegion)
		if stored {
			assert.NoError(t, err, "cargoship list %s, as the message gives it:\n%s", c[1], out)
			continue
		}
		assert.NotEqual(t, ExitUsage, ExitCode(err), "cargoship list %s, as the message gives it: %v\n%s", c[1], err, out)
	}
	return len(cmds)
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
	assert.Equal(t, 1, listsRun3010(t, msg, true), "a list of the root, which holds C:\n%s", msg)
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
	assert.Equal(t, 1, listsRun3010(t, err.Error(), true), "a list of the root, which holds B:\n%s", err)
}

// TestBalance_RefusesAKeyInANestedRootThatHoldsNoManifestYet pins the #3010
// review, round 2, 2: a nested upload root that holds a chunk but no
// manifest yet, as an upload still storing its first chunks does, is no
// root StoredUploads.Holding finds. Round 1 left it to the look before the
// deletes, which kept the chunk; but --execute had by then written that
// upload's files into this one's new chunks, and stored this upload's
// manifest naming them. The look for what CargoShip writes in an upload
// root nested in its own (nestedUploads, #2877) runs before it plans, and
// refuses, naming the root, what it holds, and how to check it.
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
	before := e.keys(t, prefix)
	root := "s3://" + e.bucket + "/" + inner + "/uploads/" + b + "/"

	out, err := e.balance(t, prefix, a, nil, "--dry-run", "--threshold", "1.01")
	assert.Error(t, err, out)
	assert.Contains(t, out, "This balance --execute would be REFUSED")
	assert.Contains(t, out, root)

	out, err = e.balance(t, prefix, a, nil, "--execute", "--yes", "--threshold", "1.01")
	t.Log(out, err)
	assert.Equal(t, before, e.keys(t, prefix), "nothing was written or deleted")
	assert.NotContains(t, out, "Files moved")
	require.Error(t, err, out)
	msg := err.Error()
	assert.Contains(t, msg, "refusing to balance upload "+a+", so nothing was read or written")
	assert.Contains(t, msg, "s3://"+e.bucket+"/"+planted+": that is in, or beside, "+root+", an upload root inside "+
		"this upload's own that holds shard-0/")
	assert.Contains(t, msg, "aws s3 ls --recursive "+root)
	assert.Equal(t, 1, listsRun3010(t, msg, false), "a list of the root, which holds no manifest:\n%s", msg)
}

// TestBalance_RefusesAChunkReadAtItsSlashedTwinInANestedRoot pins the #3010
// review, round 2, 3 and 4: a balance reads a chunk at its alternates when
// S3 doesn't hold it at its key (manifest.ObjectKeys.Alternates), the first
// its pre-#1012 slashed twin, <prefix>//uploads/…, and deletes it there once
// vacated. Round 1 asked StoredUploads.Holding only about its key, whose
// roots hold no other upload's manifest, so it moved the files of the upload
// stored in the twin's nested root into this one. It asks about each key a
// chunk may be read at, and looks there for what CargoShip writes in a
// nested upload root, before it plans.
func TestBalance_RefusesAChunkReadAtItsSlashedTwinInANestedRoot(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-twin-3010"
	a := e.upload3010(t, prefix, 4, twoFiles3010)
	inner := prefix + "/uploads/" + a + "/x"
	b := e.upload3010(t, inner, 1, map[string]int{"b.dat": 1000})
	planted := e.plant3010(t, prefix, a, inner, b)
	twinRoot := prefix + "//uploads/" + a + "/x/uploads/" + b + "/"
	e.move3010(t, inner+"/uploads/"+b+"/", twinRoot)
	twin, ok := manifest.LegacySlashedKey(prefix, planted)
	require.True(t, ok)
	require.True(t, e.stored3010(t, twin), "the chunk is at its twin")
	require.False(t, e.stored3010(t, planted), "and not at its key")
	before := e.keys(t, prefix)

	out, err := e.balance(t, prefix, a, nil, "--dry-run", "--threshold", "1.01")
	assert.Error(t, err, out)
	assert.Contains(t, out, "This balance --execute would be REFUSED")

	out, err = e.balance(t, prefix, a, nil, "--execute", "--yes", "--threshold", "1.01")
	t.Log(out, err)
	assert.Equal(t, before, e.keys(t, prefix), "nothing was written or deleted")
	assert.NotContains(t, out, "Files moved")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+planted+", which a balance may read at s3://"+e.bucket+"/"+twin+
		": that is in s3://"+e.bucket+"/"+twinRoot+", the root of another upload, whose manifest is stored there")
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
	assert.Contains(t, msg, "Allow s3:ListBucket on the prefixes s3://"+e.bucket+"/"+root+" and s3://"+e.bucket+"/"+
		prefix+"//uploads/"+a+"/, and those under them, and run the balance again")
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

// TestBalance_RefusesAChunkReadAtAnotherKeyThanItChecked pins the #3010
// review, round 3, 3: the check before a balance plans asks only about the
// key S3 lists a chunk at, the key the balance reads it at. When S3 then
// answers for it at another key, as when the chunk is gone from its key by
// the time the balance looks it up, or reads it, the balance checks that
// key before it writes anything (pipeline.RebalanceConfig.ReadElsewhere):
// at its key before #1637, in the root of the same upload's copy at the
// bucket root, it refuses, as the check before the plan refuses a chunk
// missing at its key, and writes nothing.
func TestBalance_RefusesAChunkReadAtAnotherKeyThanItChecked(t *testing.T) {
	for _, tc := range []struct {
		name    string
		methods []string
	}{
		{"gone from its key when looked up", []string{http.MethodHead, http.MethodGet}},
		{"gone from its key when read", []string{http.MethodGet}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, id := balanceUpload(t, e, prior1637, 2, 16*1024, 4, "STANDARD")
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			at := e.rebalancedAtKey(t, m)
			copies := e.copyToRoot(t, id)
			prior := strings.TrimPrefix(at, prior1637+"/")
			require.Contains(t, copies, prior)
			before := e.keys(t, prefix+"/uploads/"+id)
			var missed atomic.Int32
			proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
				if !slices.Contains(tc.methods, r.Method) || r.URL.Query().Has("list-type") ||
					r.URL.Path != "/"+e.bucket+"/"+at {
					return false
				}
				missed.Add(1)
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusNotFound)
				if r.Method != http.MethodHead {
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code>` +
						`<Message>The specified key does not exist.</Message></Error>`))
				}
				return true
			})

			out, err := e.balance(t, prefix, id, nil, "--execute")
			t.Log(out, err)
			assert.Positive(t, missed.Load(), "S3 answered the chunk missing at its key")
			assert.Equal(t, before, e.keys(t, prefix+"/uploads/"+id), "nothing was written")
			assert.ElementsMatch(t, copies, e.keys(t, "uploads/"+id), "the bucket root's copy is left alone")
			assert.NotContains(t, out, "Files moved")
			require.Error(t, err, out)
			msg := err.Error()
			assert.Contains(t, msg, "refusing to balance upload "+id+", so nothing was written")
			assert.Contains(t, msg, "- s3://"+e.bucket+"/"+at+", which a balance may read at s3://"+e.bucket+"/"+prior+
				": that is in s3://"+e.bucket+"/uploads/"+id+"/, the root of another upload, whose manifest is stored there")
			assert.Contains(t, msg, "aws s3api head-object --bucket "+e.bucket+" --key "+at)
		})
	}
}

// TestBalance_RefusesAChunkReadInAnUploadRootStillStoring pins the #3010
// review, round 3, 4: a balance reads a chunk that is gone from its key, a
// chunk a balance made before #1637 under the prefix "uploads", at its key
// before #1637, in the bucket root's uploads/<id>/. That root is no root
// nested in the upload's own, so round 2's look for an upload root nested
// there never looked at what it holds itself: an upload still storing its
// first chunks there, with no manifest yet, was missed. It refuses, naming
// the root and what it holds, and writes nothing.
//
// Round 4, 1: what it holds may be this upload's own leftovers, a chunk a
// balance that failed before #1781 left there and a multipart upload one
// left, which a balance can't tell from another upload's under the same ID.
// The refusal says so, names each, says how to check it and how to remove
// it, and once they are removed the balance runs.
//
// Round 6: it gives the command that checks each, by its exact key; and it
// names the chunk the balance reads there as one to keep, so a listing of
// the root can't be misread. It gave no command that removes anything;
// since #3079, 1, it gives the one that aborts the multipart upload, by its
// exact key and upload ID, once it has said how to tell it is a leftover,
// and still none for the chunk, which is to be kept (its review, round 2).
func TestBalance_RefusesAChunkReadInAnUploadRootStillStoring(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, prior1637, 2, 16*1024, 4, "STANDARD")
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	prior := e.rebalanced1637(t, m)
	own := prior1637 + "/" + prior
	require.False(t, e.stored3010(t, own), "the chunk is gone from its key")
	orphan := "uploads/" + id + "/shard-1/chunk-rebalance-7.tar.zst"
	e.put2141(t, orphan, []byte("cargoship-test 3010: a chunk a failed balance left"))
	mpuKey := "uploads/" + id + "/shard-2/chunk-rebalance-8.tar.zst"
	mpu, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(mpuKey)})
	require.NoError(t, err)
	mpuID := aws.ToString(mpu.UploadId)
	before := e.keys(t, prefix)

	out, err := e.balance(t, prefix, id, nil, "--dry-run")
	assert.Error(t, err, out)
	assert.Contains(t, out, "This balance --execute would be REFUSED")

	out, err = e.balance(t, prefix, id, nil, "--execute")
	t.Log(out, err)
	assert.Equal(t, before, e.keys(t, prefix), "nothing was written or deleted")
	assert.NotContains(t, out, "Files moved")
	require.Error(t, err, out)
	msg := err.Error()
	root := "s3://" + e.bucket + "/uploads/" + id + "/"
	for _, want := range []string{
		"refusing to balance upload " + id + ", so nothing was read or written",
		"- s3://" + e.bucket + "/" + own + ", which a balance may read at s3://" + e.bucket + "/" + prior + ": that is in " +
			root + ", an upload root outside this upload's own that holds what CargoShip writes in one, besides the " +
			"chunks this manifest names",
		"may be this upload's own leftovers, or another upload's under this upload's ID: CargoShip can't tell which",
		"\n  - s3://" + e.bucket + "/" + orphan + ": aws s3api head-object --bucket " + e.bucket + " --key " + orphan + "\n",
		"\n  - a multipart upload at s3://" + e.bucket + "/" + mpuKey + ", upload ID " + mpuID +
			": aws s3api list-multipart-uploads --bucket " + e.bucket + " --prefix " + mpuKey + "\n",
		"Keep these: this upload reads them",
		"\n  - s3://" + e.bucket + "/" + prior + "\n",
	} {
		assert.Contains(t, msg, want)
	}
	// #3079, 1, and its review, round 2, 3: the chunk is to be kept, as one
	// a balance vacated there may be, with no command that removes it; the
	// multipart upload, once it has said how to tell it is a leftover, has
	// the command that aborts it, by its exact key and upload ID.
	assert.NotContains(t, msg, "aws s3 rm", "no command that removes a chunk")
	assert.Contains(t, msg, "Keep each chunk named here where it is")
	tell := strings.Index(msg, "To tell whether a multipart upload named here is a leftover")
	require.GreaterOrEqual(t, tell, 0, msg)
	abort := "\n  aws s3api abort-multipart-upload --bucket " + e.bucket + " --key " + mpuKey + " --upload-id " + mpuID + "\n"
	assert.Greater(t, strings.Index(msg, abort), tell, "aborted, once it is told a leftover")
	assert.Equal(t, 1, strings.Count(msg, "abort-multipart-upload"), "and nothing else: %s", msg)
	assert.Less(t, strings.Index(msg, "Keep these"), strings.Index(msg, "\n  - s3://"+e.bucket+"/"+prior+"\n"),
		"the chunk the balance reads there is one to keep")
	assert.Equal(t, 1, listsRun3010(t, msg, false), "a list of the root, which holds no manifest:\n%s", msg)

	// Once each is confirmed and removed by hand, the balance runs.
	e.deleteKeys(t, orphan)
	_, err = e.s3.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(mpuKey), UploadId: aws.String(mpuID)})
	require.NoError(t, err)
	out, err = e.balance(t, prefix, id, nil, "--execute")
	require.NoError(t, err, out)
	requireMovedFiles(t, out)
}

// TestBalance_RefusesWhatTheRootItReadsInGainsAfterItsCheck pins the #3010
// review, round 4, 2: S3 gives a chunk gone from its key at its key before
// #1637, which the check before the plan asked about, and found nothing
// else in the bucket root's uploads/<id>/. Something stored there after that
// check, as an upload starting to store there, was unseen: the check at the
// read reused what the check before the plan listed. It lists the root
// afresh at the read, and refuses with nothing written.
func TestBalance_RefusesWhatTheRootItReadsInGainsAfterItsCheck(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, prior1637, 2, 16*1024, 4, "STANDARD")
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	prior := e.rebalanced1637(t, m)
	own := prior1637 + "/" + prior
	later := "uploads/" + id + "/shard-1/chunk-0.tar.zst"
	before := e.keys(t, prefix+"/uploads/"+id)
	var listed, stored atomic.Bool
	proxyEndpoint(t, func(_ http.ResponseWriter, r *http.Request) bool {
		// The balance's first HEAD of the chunk once the check before the
		// plan has listed the root.
		if q := r.URL.Query(); q.Has("list-type") && q.Get("prefix") == "uploads/"+id+"/" {
			listed.Store(true)
		}
		if r.Method == http.MethodHead && r.URL.Path == "/"+e.bucket+"/"+prior && listed.Load() &&
			stored.CompareAndSwap(false, true) {
			_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(later), Body: strings.NewReader("cargoship-test 3010: stored after the check")})
			assert.NoError(t, err)
		}
		return false
	})

	out, err := e.balance(t, prefix, id, nil, "--execute")
	t.Log(out, err)
	require.True(t, stored.Load(), "the balance looked the chunk up at its key before #1637")
	assert.Equal(t, before, e.keys(t, prefix+"/uploads/"+id), "nothing was written")
	assert.True(t, e.stored3010(t, prior), "the chunk is where it was")
	assert.NotContains(t, out, "Files moved")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "refusing to balance upload "+id+", so nothing was written")
	assert.Contains(t, err.Error(), "- s3://"+e.bucket+"/"+own+", which a balance may read at s3://"+e.bucket+"/"+prior)
	assert.Contains(t, err.Error(), "\n  - s3://"+e.bucket+"/"+later+": aws s3api head-object --bucket "+e.bucket+
		" --key "+later+"\n")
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
