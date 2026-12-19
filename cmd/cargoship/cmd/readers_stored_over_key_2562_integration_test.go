//go:build integration

package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// plant2562 is #2562's layout. A dataset in a bucket whose default
// encryption is SSE-KMS under kds is synced without --kms-key-id, so its
// first version g1's data and manifest are under kds and the manifest
// records no key. v3 is sealed under ka, a planter's key, straight over g1.
// Then the planter, who may store objects in the bucket and use ka, stores
// junk under ka over g1's data, after g1's manifest was written.
type plant2562 struct {
	e         *uploadEmulator
	prefix    string
	src       string
	kds, ka   string
	g1, v3    string
	data      []string
	manifests []string
}

// url returns the URL of v3.
func (p *plant2562) url() string {
	return "s3://" + p.e.bucket + "/" + p.prefix + "/uploads/" + p.v3
}

// junk2562 writes #2562's plant up to the junk.
func junk2562(t *testing.T) *plant2562 {
	t.Helper()
	e := newUploadEmulator(t)
	ctx := context.Background()
	p := &plant2562{e: e, prefix: "stored-over-key-2562", kds: e.newKey(t), ka: e.newKey(t)}
	_, err := e.s3.PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{Bucket: aws.String(e.bucket),
		ServerSideEncryptionConfiguration: &s3types.ServerSideEncryptionConfiguration{Rules: []s3types.ServerSideEncryptionRule{{
			ApplyServerSideEncryptionByDefault: &s3types.ServerSideEncryptionByDefault{
				SSEAlgorithm: s3types.ServerSideEncryptionAwsKms, KMSMasterKeyID: aws.String(p.kds)}}}}})
	require.NoError(t, err)
	p.src = writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2562 a\n"})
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
	p.manifests = finalManifests2582(t, e, p.prefix, p.g1)
	for _, k := range e.keysUnder(t, p.prefix, p.g1) {
		if !isFinalManifestName(k[len(p.prefix+"/uploads/"+p.g1+"/"):]) {
			p.data = append(p.data, k)
		}
	}
	require.NotEmpty(t, p.data, "g1 has data")
	head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(p.data[0])})
	require.NoError(t, err)
	require.Equal(t, p.kds, aws.ToString(head.SSEKMSKeyId), "g1's data is under the bucket's default key")

	// S3 dates an object to the second: the junk is stored after g1's
	// manifest.
	mh, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(p.manifests[0])})
	require.NoError(t, err)
	time.Sleep(time.Until(aws.ToTime(mh.LastModified).Add(1100 * time.Millisecond)))
	for _, k := range p.data {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: bytes.NewReader([]byte("cargoship-test 2562 junk\n")), ServerSideEncryption: s3types.ServerSideEncryptionAwsKms,
			SSEKMSKeyId: aws.String(p.ka)})
		require.NoError(t, err, k)
	}
	return p
}

// TestReaders_JunkUnderTheSealKeyStoredOverAVersionIsNoEvidenceOfIt pins
// #2562 on the emulator. Below v3, g1's data under ka matched v3's key, and
// g1's own check, which refuses its manifest stored under another key than
// its data, was what --trust-plaintext-manifest got past: `restore` of v3's
// own file with that flag alone wrote it, so ka was trusted though no flag
// named it. Data stored over since its manifest shows nothing of the key the
// version's data was stored under, under a KMS key as outside KMS: v3 is left
// unchecked, whatever is trusted.
func TestReaders_JunkUnderTheSealKeyStoredOverAVersionIsNoEvidenceOfIt(t *testing.T) {
	p := junk2562(t)
	e := p.e
	own := ownFiles2569(t, e, p.prefix, p.v3)
	unchecked := func(t *testing.T, what string) {
		t.Helper()
		assert.Contains(t, what, "couldn't be checked against how the data of upload "+p.g1)
		assert.Contains(t, what, "is stored with SSE-KMS under "+p.ka+", and S3 dates it after its manifest")
		assert.Contains(t, what, "no trust flag gets past this")
	}
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{name: "--trust-plaintext-manifest alone", flags: []string{"--trust-plaintext-manifest"}},
		{name: "nothing trusted"},
		{name: "the seal key and plaintext manifests trusted",
			flags: []string{"--trust-plaintext-manifest", "--trust-manifest-key", p.ka}},
		{name: "both keys and plaintext manifests trusted",
			flags: []string{"--trust-plaintext-manifest", "--trust-manifest-key", p.ka, "--trust-manifest-key", p.kds}},
	} {
		t.Run("restore of its own file, "+tc.name, func(t *testing.T) {
			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), append([]string{p.url(), dest, "--file", own[0], "--region", testRegion},
				tc.flags...)...)
			t.Log(out)
			require.Error(t, err, "junk under ka over g1's data is no evidence of ka:\n%s", out)
			var ue *manifest.ManifestUncheckedError
			require.ErrorAs(t, err, &ue)
			assert.Equal(t, p.g1, ue.Below)
			assert.ErrorIs(t, err, manifest.ErrDataStoredOver)
			unchecked(t, err.Error())
			assertNoFiles(t, dest)
		})
	}
	t.Run("verify --deep", func(t *testing.T) {
		out, err := runOut(t, NewVerifyCmd(), p.url(), "--deep", "--region", testRegion, "--trust-plaintext-manifest")
		t.Log(out)
		require.Error(t, err)
		unchecked(t, out)
	})
	t.Run("verify", func(t *testing.T) {
		out, _ := runOut(t, NewVerifyCmd(), p.url(), "--region", testRegion, "--trust-plaintext-manifest")
		t.Log(out)
		unchecked(t, out)
	})
	t.Run("a writer under ka", func(t *testing.T) {
		versions := len(encryptedVersions(t, e, p.prefix))
		out, err := e.syncUnder(t, p.src, p.prefix, p.ka, "--trust-plaintext-manifest")
		require.Error(t, err, "a writer doesn't build on it:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestUnchecked)
		assert.ErrorIs(t, err, manifest.ErrDataStoredOver)
		assert.Len(t, encryptedVersions(t, e, p.prefix), versions, "nothing is written")
	})
}

// TestReaders_JunkUnderTheSealKeyBelowAManifestStoredAgainNeedsTheKeyTrusted
// pins the rest of #2562: the planter also stores g1's manifest again, as it
// is, with SSE-S3, after the junk, so the junk predates it as genuine data
// does. g1's own check refuses its manifest stored outside KMS while its
// data is under ka, and --trust-plaintext-manifest got past that and so
// trusted ka. The flag trusts no key: v3's key is refused, as for data
// outside KMS below it (#2404 review 2), until --trust-manifest-key names it.
func TestReaders_JunkUnderTheSealKeyBelowAManifestStoredAgainNeedsTheKeyTrusted(t *testing.T) {
	p := junk2562(t)
	e := p.e
	time.Sleep(1100 * time.Millisecond)
	storeOutside2582(t, e, p.manifests...)
	own := ownFiles2569(t, e, p.prefix, p.v3)
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{name: "--trust-plaintext-manifest alone", flags: []string{"--trust-plaintext-manifest"}},
		{name: "nothing trusted"},
	} {
		t.Run("restore of its own file, "+tc.name, func(t *testing.T) {
			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), append([]string{p.url(), dest, "--file", own[0], "--region", testRegion},
				tc.flags...)...)
			t.Log(out)
			require.Error(t, err, "--trust-plaintext-manifest trusts no key:\n%s", out)
			assertNoFiles(t, dest)
			if tc.flags != nil {
				assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
				assert.Contains(t, err.Error(), p.ka)
			}
		})
	}
	t.Run("verify", func(t *testing.T) {
		out, _ := runOut(t, NewVerifyCmd(), p.url(), "--region", testRegion, "--trust-plaintext-manifest")
		t.Log(out)
		assert.Contains(t, out, "The manifest is not trusted")
		assert.Contains(t, out, p.ka)
	})
	// A writer under ka trusts its own key, so it isn't refused here; the
	// writer rows are the junk's above, and the unit tests'.
	t.Run("the seal key named", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), p.url(), dest, "--file", own[0], "--region", testRegion,
			"--trust-plaintext-manifest", "--trust-manifest-key", p.ka)
		t.Log(out)
		require.NoError(t, err, "a key trusted by name:\n%s", out)
	})
}
