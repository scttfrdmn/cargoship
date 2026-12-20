//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// finalManifests2582 returns the manifest objects of upload id under prefix.
func finalManifests2582(t *testing.T, e *uploadEmulator, prefix, id string) []string {
	t.Helper()
	from := prefix + "/uploads/" + id + "/"
	var out []string
	for _, k := range e.keys(t, prefix) {
		if rest, ok := strings.CutPrefix(k, from); ok && isFinalManifestName(rest) {
			out = append(out, k)
		}
	}
	require.NotEmpty(t, out)
	return out
}

// storeOutside2582 stores each object of keys again, as it is, with SSE-S3,
// which takes no KMS key: anyone who may store objects in the bucket can.
func storeOutside2582(t *testing.T, e *uploadEmulator, keys ...string) {
	t.Helper()
	ctx := context.Background()
	for _, k := range keys {
		obj, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err, k)
		body, err := io.ReadAll(obj.Body)
		_ = obj.Body.Close()
		require.NoError(t, err, k)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: bytes.NewReader(body), ServerSideEncryption: s3types.ServerSideEncryptionAes256})
		require.NoError(t, err, k)
	}
}

// TestReaders_JudgeARecordedAliasByTheKeyItNames pins B1 of PR #2582's
// security review, round 1, on the emulator. A dataset synced with
// --kms-key-id alias/..., as the docs give it, records the alias. The E2
// overwrite of #2575, its first version g1's data and manifest stored again
// under ka, a planter's key, with a version v3 sealed under ka over g1, read
// with no flag and no note: #2575 compared only a recorded key ARN or key ID
// with the data's key. The alias is resolved now (kms:DescribeKey), and names
// kds: a change of key, which needs both keys trusted.
//
// S3 reports the ARN of the key an object is stored under, also one stored
// through an alias; the emulator reports the alias as it was given. So the
// dataset is synced under kds's ARN, and g1's manifest, which the overwrite
// stores again, records the alias, as a sync with the alias records it.
func TestReaders_JudgeARecordedAliasByTheKeyItNames(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	kdsKey, err := e.kms.CreateKey(ctx, &kms.CreateKeyInput{})
	require.NoError(t, err)
	kds, ka := aws.ToString(kdsKey.KeyMetadata.Arn), e.newKey(t)
	alias := fmt.Sprintf("alias/cargoship-test-2582-%d", time.Now().UnixNano())
	_, err = e.kms.CreateAlias(ctx, &kms.CreateAliasInput{AliasName: aws.String(alias), TargetKeyId: kdsKey.KeyMetadata.KeyId})
	require.NoError(t, err)
	described, err := e.kms.DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: aws.String(alias)})
	require.NoError(t, err, "the emulator resolves an alias with DescribeKey")
	require.Equal(t, kds, aws.ToString(described.KeyMetadata.Arn))

	const prefix = "recorded-alias-2582"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2582 a\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", kds))
	_, err = e.syncUnder(t, src, prefix, ka, "--trust-manifest-key", kds)
	require.NoError(t, err)
	ev := encryptedVersions(t, e, prefix)
	require.Len(t, ev, 1)
	v3, g1 := ev[0].UploadID, ev[0].PreviousManifestID
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, g1)
	require.NoError(t, err)
	require.NotNil(t, m1.Encryption)
	m1.Encryption.DataKMSKeyID = alias
	require.NoError(t, m1.UploadToS3(ctx, e.s3, true), "g1's manifest records the alias")

	// The E2 overwrite: g1's data, then its manifest, as it was, under ka.
	var data []string
	for _, k := range e.keys(t, prefix) {
		if rest, ok := strings.CutPrefix(k, prefix+"/uploads/"+g1+"/"); ok && !isFinalManifestName(rest) {
			data = append(data, k)
		}
	}
	require.NotEmpty(t, data)
	restoreUnder2575(t, e, ka, data...)
	restoreUnder2575(t, e, ka, finalManifests2582(t, e, prefix, g1)...)

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v3
	own := ownFiles2569(t, e, prefix, v3)
	recorded := "while its manifest records its data under " + alias + ", which names " + kds + " now"
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{name: "nothing trusted"},
		{name: "the seal key trusted", flags: []string{"--trust-manifest-key", ka}},
		{name: "the seal key and plaintext manifests trusted",
			flags: []string{"--trust-manifest-key", ka, "--trust-plaintext-manifest"}},
		{name: "the key the alias names trusted", flags: []string{"--trust-manifest-key", kds}},
	} {
		t.Run("restore of its own file, "+tc.name, func(t *testing.T) {
			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), append([]string{url, dest, "--file", own[0], "--region", testRegion},
				tc.flags...)...)
			t.Log(out)
			require.Error(t, err, "g1's data is under ka, and the alias it records names kds:\n%s", out)
			assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
			assert.Contains(t, err.Error(), recorded)
			assertNoFiles(t, dest)
		})
	}
	t.Run("verify", func(t *testing.T) {
		out, _ := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
		t.Log(out)
		assert.Contains(t, out, "The manifest is not trusted")
		assert.Contains(t, out, recorded)
	})
	t.Run("a writer under ka", func(t *testing.T) {
		versions := len(encryptedVersions(t, e, prefix))
		out, err := e.syncUnder(t, src, prefix, ka)
		require.Error(t, err, "a writer doesn't build on it:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), recorded)
		assert.Len(t, encryptedVersions(t, e, prefix), versions, "nothing is written")
	})
	t.Run("both keys trusted", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--file", own[0], "--region", testRegion,
			"--trust-manifest-key", ka, "--trust-manifest-key", kds)
		t.Log(out)
		require.NoError(t, err, "a change of key between two keys trusted:\n%s", out)
		assert.Contains(t, out, "trusted on request")
	})
}

// TestReaders_DataOutsideKMSUnderARecordedKeyIsUnchecked pins B2 of PR
// #2582's security review, round 1, on the emulator. A dataset synced under
// kds has a version v3 sealed under ka, a planter's key, straight over its
// first version g1. Then g1's data, and its manifest, as it was, recording
// kds, are stored again with SSE-S3, which takes no KMS key. `restore` of
// v3's own file with ka and --trust-plaintext-manifest wrote it: data outside
// KMS showed no key, and the flag got past g1's own check. No CargoShip
// writer since v0.52.0 stores data outside KMS while its manifest records a
// key (#2598 review round 2, R2-B2), so that data shows nothing: v3 is left
// unchecked, whatever is trusted, and a writer refuses it.
func TestReaders_DataOutsideKMSUnderARecordedKeyIsUnchecked(t *testing.T) {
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
	storeOutside2582(t, e, data...)
	storeOutside2582(t, e, finalManifests2582(t, e, p.prefix, p.g1.UploadID)...)

	url := p.url(p.v3)
	own := ownFiles2569(t, e, p.prefix, p.v3)
	unchecked := func(t *testing.T, what string) {
		t.Helper()
		assert.Contains(t, what, "its data is stored outside KMS while its manifest records a KMS key for it")
		assert.Contains(t, what, "no trust flag gets past this")
		assert.Contains(t, what, "store it again under "+p.kds+", the KMS key its manifest records")
	}
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{name: "the seal key and plaintext manifests trusted",
			flags: []string{"--trust-manifest-key", p.ka, "--trust-plaintext-manifest"}},
		{name: "both keys and plaintext manifests trusted",
			flags: []string{"--trust-manifest-key", p.ka, "--trust-manifest-key", p.kds, "--trust-plaintext-manifest"}},
	} {
		t.Run("restore of its own file, "+tc.name, func(t *testing.T) {
			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), append([]string{url, dest, "--file", own[0], "--region", testRegion},
				tc.flags...)...)
			t.Log(out)
			require.Error(t, err, "g1's data is outside KMS, and its manifest records kds:\n%s", out)
			var ue *manifest.ManifestUncheckedError
			require.ErrorAs(t, err, &ue)
			assert.Equal(t, p.g1.UploadID, ue.Below)
			unchecked(t, err.Error())
			assertNoFiles(t, dest)
		})
	}
	t.Run("verify", func(t *testing.T) {
		out, _ := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--trust-plaintext-manifest",
			"--trust-manifest-key", p.ka)
		t.Log(out)
		unchecked(t, out)
		assert.NotContains(t, out, "run the command again")
	})
	t.Run("a writer under ka", func(t *testing.T) {
		versions := len(encryptedVersions(t, e, p.prefix))
		out, err := e.syncUnder(t, p.src, p.prefix, p.ka, "--trust-plaintext-manifest", "--trust-manifest-key", p.kds)
		require.Error(t, err, "a writer doesn't build on it:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestUnchecked)
		assert.ErrorIs(t, err, manifest.ErrDataOutsideRecordedKey)
		assert.Contains(t, err.Error(), "Store upload "+p.g1.UploadID+"'s data again under "+p.kds)
		assert.Len(t, encryptedVersions(t, e, p.prefix), versions, "nothing is written")
	})
}

// TestReaders_DataOutsideKMSUnderAnAliasTheReaderCantResolveIsUnchecked pins
// R2-B1 of PR #2582's security review, round 2, on the emulator, as
// TestReaders_DataOutsideKMSUnderARecordedKeyIsUnchecked pins B2: g1's
// manifest records an alias that KMS doesn't find, so no reader resolves it.
// Data outside KMS under such a manifest was judged so only when the alias
// was resolved, so `restore` of v3's own file with ka and
// --trust-plaintext-manifest wrote it. What the manifest records shows it,
// resolved or not.
func TestReaders_DataOutsideKMSUnderAnAliasTheReaderCantResolveIsUnchecked(t *testing.T) {
	p := genuine2515(t)
	e, ctx := p.e, context.Background()
	e.deleteKeys(t, manifest.UploadKey(p.prefix, p.g2.UploadID, manifest.EncryptedManifestFileNameGZ))
	_, err := e.syncUnder(t, p.src, p.prefix, p.ka, "--trust-manifest-key", p.kds)
	require.NoError(t, err)
	ev := encryptedVersions(t, e, p.prefix)
	require.Len(t, ev, 1)
	require.Equal(t, p.g1.UploadID, ev[0].PreviousManifestID, "v3 builds on g1")
	p.v3 = ev[0].UploadID

	alias := fmt.Sprintf("alias/cargoship-test-2582-gone-%d", time.Now().UnixNano())
	_, err = e.kms.DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: aws.String(alias)})
	require.Error(t, err, "the emulator finds no such alias")
	require.NotNil(t, p.g1.Encryption)
	p.g1.Encryption.DataKMSKeyID = alias
	require.NoError(t, p.g1.UploadToS3(ctx, e.s3, true), "g1's manifest records the alias")
	data := p.dataKeys(t, p.g1.UploadID)
	require.NotEmpty(t, data)
	storeOutside2582(t, e, data...)
	storeOutside2582(t, e, finalManifests2582(t, e, p.prefix, p.g1.UploadID)...)

	url := p.url(p.v3)
	own := ownFiles2569(t, e, p.prefix, p.v3)
	unchecked := func(t *testing.T, what string) {
		t.Helper()
		assert.Contains(t, what, "its data is stored outside KMS while its manifest records a KMS key for it")
		assert.Contains(t, what, "no trust flag gets past this")
		assert.Contains(t, what, "store it again under "+alias+", the KMS key its manifest records")
	}
	t.Run("restore of its own file, the seal key and plaintext manifests trusted", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--file", own[0], "--region", testRegion,
			"--trust-manifest-key", p.ka, "--trust-plaintext-manifest")
		t.Log(out)
		require.Error(t, err, "g1's data is outside KMS, and its manifest records %s:\n%s", alias, out)
		var ue *manifest.ManifestUncheckedError
		require.ErrorAs(t, err, &ue)
		assert.Equal(t, p.g1.UploadID, ue.Below)
		assert.ErrorIs(t, ue.Err, manifest.ErrDataOutsideRecordedKey)
		unchecked(t, err.Error())
		assertNoFiles(t, dest)
	})
	t.Run("verify", func(t *testing.T) {
		out, _ := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--trust-plaintext-manifest",
			"--trust-manifest-key", p.ka)
		t.Log(out)
		unchecked(t, out)
		assert.Contains(t, out, "an alias this reader couldn't resolve", "KMS finds no such alias, which is noted")
		assert.NotContains(t, out, "run the command again")
	})
	t.Run("a writer under ka", func(t *testing.T) {
		versions := len(encryptedVersions(t, e, p.prefix))
		out, err := e.syncUnder(t, p.src, p.prefix, p.ka, "--trust-plaintext-manifest", "--trust-manifest-key", p.kds)
		require.Error(t, err, "a writer doesn't build on it:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestUnchecked)
		assert.ErrorIs(t, err, manifest.ErrDataOutsideRecordedKey)
		assert.Contains(t, err.Error(), "Store upload "+p.g1.UploadID+"'s data again under "+alias)
		assert.Len(t, encryptedVersions(t, e, p.prefix), versions, "nothing is written")
	})
}
