//go:build integration

package cmd

import (
	"context"
	"fmt"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestScuttle_RefusesWhileARootedRootHoldsAnUploadsData pins #2141 (c) against
// the emulator, in a versioned bucket, which the emulator needed before
// v0.136.0 to keep "/k" and "k" apart (#2142); it keeps them apart in any
// bucket now, as S3 does. Upload V's manifest at p/uploads/<id>/ records "/p",
// and its data is under /p/uploads/<id>/, as a v0.44.0–v0.51.1 resume of a
// state a release before v0.44.0 saved for s3://b//p leaves it (rootUpload). A
// scuttle of p deleted the manifest, left the data billed with nothing naming
// it, closed the entry whole, and exited 0. It refuses now, in a dry run too,
// naming the root and the objects there, and deletes nothing.
//
// #2141 (c) review, N4: the way forward it named, the scuttle of that root,
// deleted the data and recorded nothing, so the entry stayed open on what
// was gone until the scuttle of p closed it, and for good when that wasn't
// run. It names the delete of the upload now, which deletes its objects
// under both its roots and closes its entry whole; the scuttle of p then
// goes on.
func TestScuttle_RefusesWhileARootedRootHoldsAnUploadsData(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	prefix := fmt.Sprintf("scuttle-rooted-2141-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10), "b/c.txt": strings.Repeat("c", 32<<10)})
	id := e.uploadedIDWith(t, src, prefix, "--project", "p")
	rooted := e.rootUpload(t, prefix, id)
	manifests := e.keysUnder(t, prefix, id)
	require.NotEmpty(t, manifests)
	root := "/" + prefix + "/uploads/" + id + "/"
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewScuttleCmd(), append([]string{"--bucket", e.bucket, "--prefix", prefix, "--region", testRegion},
			args...)...)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Contains(t, err.Error(), fmt.Sprintf("upload %q, whose manifest records the prefix %q", id, "/"+prefix), args)
		assert.Contains(t, err.Error(), "objects of it are under s3://"+e.bucket+"/"+root+" (", args)
		for _, k := range rooted {
			assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+k, "%v: it names the objects", args)
		}
		assert.Contains(t, err.Error(), "Nothing was deleted", args)
		assert.Contains(t, err.Error(), "cargoship delete "+url, args)
		assert.NotContains(t, err.Error(), "cargoship scuttle --bucket "+e.bucket+" --prefix "+root, args)
		assert.Equal(t, manifests, e.keysUnder(t, prefix, id), "%v: its manifest is kept", args)
		assert.ElementsMatch(t, rooted, e.keys(t, strings.TrimSuffix(root, "/")), "%v: and its data", args)
		assert.Len(t, openEntriesOf(t, id), 1, "%v: its entry stays open", args)
	}

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, "the delete the refusal names:\n%s", out)
	assert.Empty(t, e.keys(t, strings.TrimSuffix(root, "/")), "its data is deleted")
	assert.Empty(t, e.keysUnder(t, prefix, id), "and its manifest")
	entries := accrualEntryOf(t, id)
	require.Len(t, entries, 1)
	require.Len(t, entries[0].Closes, 1, "the delete is recorded")
	assert.True(t, entries[0].Closes[0].Whole)
	assert.Equal(t, cost.CloseDelete, entries[0].Closes[0].Reason)
	assert.Empty(t, openEntriesOf(t, id), "the entry is closed whole")
	out, err = runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", prefix, "--force", "--region", testRegion)
	require.NoError(t, err, "then the scuttle of the prefix:\n%s", out)
}

// TestScuttle_ReadsAnEncryptedManifestToJudgeWhatARootedRootHolds pins the
// #2141 (c) review against the emulator. Upload V, under p, has an
// encrypted manifest that records p, and an object of no chunk's shape is
// under /p/uploads/<id>/. Nothing read of the manifest told whether it
// records "/p", so the scuttle of p was refused. It is read now as restore
// reads it, with the caller's own KMS access. While KMS won't decrypt it,
// the scuttle is refused, naming the manifest, the root and the object, and
// deletes nothing. Once it decrypts, it records p and names nothing there,
// and the scuttle went on, taking the object for another tool's. #2696: it
// may be a file of V's, as a direct upload from v0.31.0 to v0.43.x stored
// its files at uploads/<id>/<path>, so the scuttle is refused still, naming
// it, and deletes nothing. The #2774 review, finding 1: it may be another
// tool's too, so the way on names no command that deletes it, as a scuttle
// of the root would. Moved out of the root, as the way on says, it is kept,
// and the scuttle of p goes on.
func TestScuttle_ReadsAnEncryptedManifestToJudgeWhatARootedRootHolds(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("scuttle-sealed-2141-%d", time.Now().UnixNano())
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10)})
	id := e.uploadedIDWith(t, src, prefix, "--project", "p", "--kms-key-id", key, "--encrypt-manifest")
	stray := "/" + prefix + "/uploads/" + id + "/other-tool.bin"
	_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(stray),
		Body: strings.NewReader("x")})
	require.NoError(t, err)
	manifests := e.keysUnder(t, prefix, id)
	require.NotEmpty(t, manifests)

	_, err = e.kms.DisableKey(ctx, &kms.DisableKeyInput{KeyId: aws.String(key)})
	require.NoError(t, err)
	out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", prefix, "--dry-run", "--region", testRegion)
	require.Error(t, err, "KMS won't decrypt it:\n%s", out)
	assert.Contains(t, err.Error(), fmt.Sprintf("upload %q, whose manifest %q can't be read to tell whether it records the prefix %q",
		id, "s3://"+e.bucket+"/"+prefix+"/uploads/"+id+"/manifest.encrypted.json.gz", "/"+prefix))
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+stray, "it names the object")
	assert.Contains(t, err.Error(), "Nothing was deleted")
	assert.Equal(t, manifests, e.keysUnder(t, prefix, id), "its manifest is kept")

	_, err = e.kms.EnableKey(ctx, &kms.EnableKeyInput{KeyId: aws.String(key)})
	require.NoError(t, err)
	root := strings.TrimSuffix(stray, "other-tool.bin")
	out, err = runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", prefix, "--force", "--region", testRegion)
	require.Error(t, err, "its manifest decrypts and records the prefix, but the object there may be V's:\n%s", out)
	assert.Contains(t, err.Error(), fmt.Sprintf("upload %q, whose manifest records the prefix %q and names nothing under its "+
		"rooted roots, but objects are there", id, prefix))
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+stray, "it names the object")
	assert.Contains(t, err.Error(), "Nothing was deleted")
	assert.Contains(t, err.Error(), fmt.Sprintf("Find out whose each object under %q is before you remove any, and don't "+
		"scuttle that root", "s3://"+e.bucket+"/"+root))
	assert.NotContains(t, err.Error(), "cargoship scuttle --bucket", "no command that deletes it")
	assert.Equal(t, manifests, e.keysUnder(t, prefix, id), "its manifest is kept")
	assert.Equal(t, []string{stray}, e.keys(t, strings.TrimSuffix(root, "/")), "and the object")

	// It is another tool's: moved out of the root, as the way on says.
	kept := prefix + "-other-tool/other-tool.bin"
	_, err = e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(kept),
		CopySource: aws.String(e.bucket + "/" + stray)})
	require.NoError(t, err)
	_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(stray)})
	require.NoError(t, err)
	out, err = runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", prefix, "--force", "--region", testRegion)
	require.NoError(t, err, "then the scuttle of the prefix:\n%s", out)
	assert.Empty(t, e.keysUnder(t, prefix, id))
	assert.Equal(t, []string{kept}, e.keys(t, path.Dir(kept)), "the other tool's object is kept")
}
