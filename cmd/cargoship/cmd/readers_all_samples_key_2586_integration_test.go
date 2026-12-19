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
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// plant2586 is #2586's layout. A dataset in a bucket whose default
// encryption is SSE-KMS under kds is synced without --kms-key-id, a small
// tree, which goes direct, one data object a file, so its first version g1's
// data and manifest are under kds and the manifest records no key. v3 is
// sealed under ka, a planter's key, over g1. Then the planter, who may store
// objects in the bucket and use ka, stores junk under ka over g1's first
// sampled data object only, after g1's manifest, and g1's manifest again
// under ka, after the junk: the junk predates it, and g1's own check passes
// its manifest, stored under the key of that data.
type plant2586 struct {
	e       *uploadEmulator
	prefix  string
	src     string
	kds, ka string
	g1, v3  string
	first   string // g1's first sampled data object, the junk
}

// url returns the URL of v3.
func (p *plant2586) url() string {
	return "s3://" + p.e.bucket + "/" + p.prefix + "/uploads/" + p.v3
}

// newPlant2586 writes #2586's plant.
func newPlant2586(t *testing.T) *plant2586 {
	t.Helper()
	e := newUploadEmulator(t)
	ctx := context.Background()
	p := &plant2586{e: e, prefix: "all-samples-key-2586", kds: e.newKey(t), ka: e.newKey(t)}
	_, err := e.s3.PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{Bucket: aws.String(e.bucket),
		ServerSideEncryptionConfiguration: &s3types.ServerSideEncryptionConfiguration{Rules: []s3types.ServerSideEncryptionRule{{
			ApplyServerSideEncryptionByDefault: &s3types.ServerSideEncryptionByDefault{
				SSEAlgorithm: s3types.ServerSideEncryptionAwsKms, KMSMasterKeyID: aws.String(p.kds)}}}}})
	require.NoError(t, err)
	p.src = writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2586 a\n",
		"b.txt": "cargoship-test 2586 b\n",
		"c.txt": "cargoship-test 2586 c\n",
	})
	require.NoError(t, e.sync(t, p.src, p.prefix))
	// A writer judges each key below (#2515): the planter may write the
	// same objects by hand.
	_, err = e.syncUnder(t, p.src, p.prefix, p.ka, "--trust-manifest-key", p.kds)
	require.NoError(t, err)
	ev := encryptedVersions(t, e, p.prefix)
	require.Len(t, ev, 1)
	p.v3, p.g1 = ev[0].UploadID, ev[0].PreviousManifestID
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, p.g1)
	require.NoError(t, err)
	if m1.Encryption != nil {
		require.Empty(t, m1.Encryption.DataKMSKeyID, "g1's manifest records no key")
	}
	// The read samples g1's objects in the order its manifest names them:
	// its chunks, then its files.
	at := manifest.NewObjectKeys(m1, p.prefix)
	var named []string
	for _, c := range m1.Chunks {
		named = append(named, at.Key(c.S3Key))
	}
	for _, f := range m1.Files {
		named = append(named, at.Key(f.S3Key))
	}
	root := p.prefix + "/uploads/" + p.g1 + "/"
	named = slices.DeleteFunc(named, func(k string) bool { return !strings.HasPrefix(k, root) })
	require.GreaterOrEqual(t, len(named), 2, "g1 has several data objects")
	p.first = named[0]
	for _, k := range named {
		head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err, k)
		require.Equal(t, p.kds, aws.ToString(head.SSEKMSKeyId), "g1's data is under the bucket's default key")
	}

	// S3 dates an object to the second: the junk is stored after g1's
	// manifest, and the manifest again after the junk.
	manifests := finalManifests2582(t, e, p.prefix, p.g1)
	mh, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(manifests[0])})
	require.NoError(t, err)
	time.Sleep(time.Until(aws.ToTime(mh.LastModified).Add(1100 * time.Millisecond)))
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(p.first),
		Body: bytes.NewReader([]byte("cargoship-test 2586 junk\n")), ServerSideEncryption: s3types.ServerSideEncryptionAwsKms,
		SSEKMSKeyId: aws.String(p.ka)})
	require.NoError(t, err)
	time.Sleep(1100 * time.Millisecond)
	for _, k := range manifests {
		_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			CopySource: aws.String(e.bucket + "/" + k), ServerSideEncryption: s3types.ServerSideEncryptionAwsKms,
			SSEKMSKeyId: aws.String(p.ka), MetadataDirective: s3types.MetadataDirectiveCopy})
		require.NoError(t, err, "store %s again under ka", k)
	}
	return p
}

// TestReaders_OneSampleStoredOverUnderTheSealKeyIsAChangeOfKey pins #2586 on
// the emulator. Below v3, the read judged g1 by its first sampled object,
// the junk under ka, which matched v3's key, and g1's own check passed its
// manifest stored again under ka: `restore` of v3's own file, and plain
// `verify`, took no flag, though g1's other objects are under kds. Each
// sampled object is compared now: g1's data under kds beside the junk under
// ka is a change of key, which reads only with both keys trusted, and a
// writer under ka doesn't build on it.
func TestReaders_OneSampleStoredOverUnderTheSealKeyIsAChangeOfKey(t *testing.T) {
	p := newPlant2586(t)
	e := p.e
	own := ownFiles2569(t, e, p.prefix, p.v3)
	refused := func(t *testing.T, what string) {
		t.Helper()
		assert.Contains(t, what, "upload "+p.v3+"'s encrypted manifest")
		assert.Contains(t, what, "the data of upload "+p.g1+", the version it builds on, is stored with SSE-KMS under "+p.kds)
		assert.Contains(t, what, "and its data object "+p.first+" under KMS key "+p.ka)
		assert.Contains(t, what, "sampled data is under two keys")
	}
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{name: "nothing trusted"},
		{name: "--trust-plaintext-manifest", flags: []string{"--trust-plaintext-manifest"}},
		{name: "the seal key trusted", flags: []string{"--trust-manifest-key", p.ka}},
	} {
		t.Run("restore of its own file, "+tc.name, func(t *testing.T) {
			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), append([]string{p.url(), dest, "--file", own[0], "--region", testRegion},
				tc.flags...)...)
			t.Log(out)
			require.Error(t, err, "g1's data under kds beside the junk under ka is a change of key:\n%s", out)
			assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
			refused(t, err.Error())
			assertNoFiles(t, dest)
		})
	}
	t.Run("verify", func(t *testing.T) {
		out, _ := runOut(t, NewVerifyCmd(), p.url(), "--region", testRegion)
		t.Log(out)
		assert.Contains(t, out, "The manifest is not trusted")
		refused(t, out)
	})
	t.Run("a writer under ka", func(t *testing.T) {
		versions := len(encryptedVersions(t, e, p.prefix))
		out, err := e.syncUnder(t, p.src, p.prefix, p.ka)
		require.Error(t, err, "a writer doesn't build on it:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "is stored under KMS key "+p.kds+", and its data object "+p.first+
			" under KMS key "+p.ka)
		assert.Len(t, encryptedVersions(t, e, p.prefix), versions, "nothing is written")
	})
	t.Run("both keys trusted", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), p.url(), dest, "--file", own[0], "--region", testRegion,
			"--trust-manifest-key", p.ka, "--trust-manifest-key", p.kds)
		t.Log(out)
		require.NoError(t, err, "a change of key between two keys trusted:\n%s", out)
	})
}
