//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// restoreUnder2575 stores each object of keys again, as it is, but under
// KMS key key, as anyone who may store objects in the bucket and use key
// can: over a version's data, junk would do as well.
func restoreUnder2575(t *testing.T, e *uploadEmulator, key string, keys ...string) {
	t.Helper()
	ctx := context.Background()
	for _, k := range keys {
		obj, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err, k)
		body, err := io.ReadAll(obj.Body)
		_ = obj.Body.Close()
		require.NoError(t, err, k)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: bytes.NewReader(body), ServerSideEncryption: s3types.ServerSideEncryptionAwsKms,
			SSEKMSKeyId: aws.String(key)})
		require.NoError(t, err, k)
	}
}

// TestReaders_RefuseAVersionWhoseDataIsntUnderTheKeyItsManifestRecords pins
// #2575 on the emulator (probe E2 of #2573's review). A dataset synced under
// kds has a version v3 sealed under ka, a planter's key, written straight
// over its first version g1. Then g1's data objects are stored again under
// ka, and its manifest, as it was, recording kds, is stored again under ka
// too. Below v3, g1's data under ka matched the seal key, and g1's own check
// passed its manifest stored under the key of its data, so `restore` of v3's
// own file, the plant's payload, wrote it with no flag and no note. g1's
// manifest records kds, which its data isn't under: a change of key, which
// needs both keys trusted.
func TestReaders_RefuseAVersionWhoseDataIsntUnderTheKeyItsManifestRecords(t *testing.T) {
	p := genuine2515(t)
	e := p.e
	e.deleteKeys(t, manifest.UploadKey(p.prefix, p.g2.UploadID, manifest.EncryptedManifestFileNameGZ))
	_, err := e.syncUnder(t, p.src, p.prefix, p.ka, "--trust-manifest-key", p.kds)
	require.NoError(t, err)
	ev := encryptedVersions(t, e, p.prefix)
	require.Len(t, ev, 1)
	require.Equal(t, p.g1.UploadID, ev[0].PreviousManifestID, "v3 builds on g1")
	p.v3 = ev[0].UploadID
	require.Equal(t, p.kds, p.g1.Encryption.DataKMSKeyID, "g1's manifest records kds")

	data := p.dataKeys(t, p.g1.UploadID)
	require.NotEmpty(t, data)
	restoreUnder2575(t, e, p.ka, data...)
	from := p.prefix + "/uploads/" + p.g1.UploadID + "/"
	var manifests []string
	for _, k := range e.keys(t, p.prefix) {
		if rest, ok := strings.CutPrefix(k, from); ok && isFinalManifestName(rest) {
			manifests = append(manifests, k)
		}
	}
	require.NotEmpty(t, manifests)
	restoreUnder2575(t, e, p.ka, manifests...)

	url := p.url(p.v3)
	own := ownFiles2569(t, e, p.prefix, p.v3)
	refused := func(t *testing.T, what string, err error) {
		t.Helper()
		require.Error(t, err, "g1's data is under ka, and its manifest records kds:\n%s", what)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, what, "the data of upload "+p.g1.UploadID)
		assert.Contains(t, what, "while its manifest records its data under "+p.kds)
		assert.Contains(t, what, p.ka)
	}
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{name: "nothing trusted"},
		{name: "the recorded key trusted", flags: []string{"--trust-manifest-key", p.kds}},
		{name: "the seal key trusted", flags: []string{"--trust-manifest-key", p.ka}},
		{name: "the seal key and plaintext manifests trusted",
			flags: []string{"--trust-manifest-key", p.ka, "--trust-plaintext-manifest"}},
	} {
		t.Run("restore of its own file, "+tc.name, func(t *testing.T) {
			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), append([]string{url, dest, "--file", own[0], "--region", testRegion},
				tc.flags...)...)
			t.Log(out)
			require.Error(t, err, "restore of %s, v3's own file, with %v:\n%s", own[0], tc.flags, out)
			refused(t, err.Error(), err)
			assertNoFiles(t, dest)
		})
	}
	t.Run("verify --deep", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
		t.Log(out)
		refused(t, out, err)
		assert.NotContains(t, out, "Deep verification PASS")
	})
	t.Run("verify", func(t *testing.T) {
		out, _ := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
		t.Log(out)
		assert.Contains(t, out, "The manifest is not trusted")
		assert.Contains(t, out, "while its manifest records its data under "+p.kds)
	})
	t.Run("a writer under ka", func(t *testing.T) {
		versions := len(encryptedVersions(t, e, p.prefix))
		out, err := e.syncUnder(t, p.src, p.prefix, p.ka)
		require.Error(t, err, "a writer doesn't build on it:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "while its manifest records its data under "+p.kds)
		assert.Len(t, encryptedVersions(t, e, p.prefix), versions, "nothing is written")
	})
	t.Run("both keys trusted", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--file", own[0], "--region", testRegion,
			"--trust-manifest-key", p.ka, "--trust-manifest-key", p.kds)
		t.Log(out)
		require.NoError(t, err, "a change of key between two keys trusted:\n%s", out)
		assert.Contains(t, out, "trusted on request")
	})
}
