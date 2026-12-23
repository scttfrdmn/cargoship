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
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScuttle_DecryptsAnEncryptedManifestInARootedRootAsItsUploads pins
// #2780 against the emulator. Upload V, under p, has an encrypted manifest
// that records p and names nothing under /p/uploads/<id>/. That root holds
// an encrypted manifest of V, as a release before v0.44.0 stored one for
// s3://b//p. Scuttle couldn't read it, so it took it for one that may be
// another upload's, and named no way on. It is decrypted now, with the
// caller's own KMS access, bound to V (CSH-SEC-004): V's own decrypts, and
// the way on is the scuttle of the root. Another upload's, W's, sealed for
// W, doesn't decrypt as V's, and the way on deletes nothing there.
func TestScuttle_DecryptsAnEncryptedManifestInARootedRootAsItsUploads(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("scuttle-sealed-2780-%d", time.Now().UnixNano())
	key := e.newKey(t)
	sealedOf := func(id string) string {
		t.Helper()
		for _, k := range e.keysUnder(t, prefix, id) {
			if name := path.Base(k); strings.HasPrefix(name, "manifest.encrypted.json") {
				return k
			}
		}
		require.FailNow(t, "no encrypted manifest", "upload %s", id)
		return ""
	}
	v := e.uploadedIDWith(t, writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10)}), prefix,
		"--project", "p", "--kms-key-id", key, "--encrypt-manifest")
	w := e.uploadedIDWith(t, writeSourceTree(t, map[string]string{"b.txt": strings.Repeat("b", 64<<10)}), prefix,
		"--project", "p", "--kms-key-id", key, "--encrypt-manifest")
	root := "/" + prefix + "/uploads/" + v + "/"
	vSealed := sealedOf(v)
	stored := root + path.Base(vSealed)
	storeThere := func(from string) {
		t.Helper()
		_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(stored),
			CopySource: aws.String(e.bucket + "/" + from)})
		require.NoError(t, err)
	}
	scuttle := "cargoship scuttle --bucket " + e.bucket + " --prefix " + root

	storeThere(vSealed)
	out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", prefix, "--dry-run", "--region", testRegion)
	require.Error(t, err, "V's manifest there, held:\n%s", out)
	assert.Contains(t, err.Error(), fmt.Sprintf("upload %q, whose manifest records the prefix %q and names nothing under its "+
		"rooted roots, but objects are there", v, prefix))
	assert.Contains(t, err.Error(), scuttle, "it is V's, so the way on is the scuttle of the root")
	assert.NotContains(t, err.Error(), "Find out whose")

	storeThere(sealedOf(w))
	out, err = runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", prefix, "--dry-run", "--region", testRegion)
	require.Error(t, err, "W's manifest there, held:\n%s", out)
	assert.Contains(t, err.Error(), fmt.Sprintf("%q, an encrypted manifest that doesn't decrypt here as one of upload %q (",
		"s3://"+e.bucket+"/"+stored, v))
	assert.Contains(t, err.Error(), fmt.Sprintf("Find out whose each object under %q is before you remove any",
		"s3://"+e.bucket+"/"+root))
	assert.NotContains(t, err.Error(), "cargoship scuttle --bucket", "no command that deletes it")
	assert.Equal(t, []string{stored}, e.keys(t, strings.TrimSuffix(root, "/")), "and nothing was deleted")
}
