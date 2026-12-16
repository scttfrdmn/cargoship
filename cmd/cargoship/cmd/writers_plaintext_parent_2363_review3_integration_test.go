//go:build integration

package cmd

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSync_EncryptingAPlaintextDatasetUnderANewKeyNeedsTheOldKeyTrusted is
// the #2363 review's third round, first finding, as a user meets it. A
// plaintext dataset is stored under K1. `sync --kms-key-id K2
// --encrypt-manifest` wrote a version sealed under K2 over it, which every
// read refuses: its data, the first under a KMS key below it, is under K1.
// Each sync after it built on that version, exit 0, and the dataset could be
// read only with flags nothing had named. The writer now refuses it, naming
// K1, and builds with --trust-manifest-key K1. Under the same key, a sync
// that turns --encrypt-manifest on needs nothing.
func TestSync_EncryptingAPlaintextDatasetUnderANewKeyNeedsTheOldKeyTrusted(t *testing.T) {
	e := newUploadEmulator(t)
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "plain-then-sealed"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test review3 a\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	require.Empty(t, encryptedVersions(t, e, prefix), "a plaintext manifest, under K1")

	touchFile(t, src, "b.txt", "cargoship-test review3 b\n", time.Now().Add(-time.Hour))
	err := e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest")
	require.Error(t, err, "a version sealed under K2 over data under K1 is one every read refuses")
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "is stored under KMS key "+k1)
	assert.Contains(t, err.Error(), "--trust-manifest-key "+k1)
	require.Empty(t, encryptedVersions(t, e, prefix), "nothing is stored")

	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--trust-manifest-key", k1))
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 1)
	head := vs[0]
	require.NotEmpty(t, head.PreviousManifestID, "it builds on the plaintext version")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + head.UploadID

	// #2363 review 4: a read trusts the change by the key the version is
	// sealed under, K2, where the writer was given K1; and since #2415 a
	// change of key only when both keys are trusted, so neither alone does.
	for _, k := range []string{k1, k2} {
		out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--trust-manifest-key", k, "--region", testRegion)
		require.Error(t, err, "a change of key is trusted only when both keys are, not %s alone:\n%s", k, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), "--trust-manifest-key "+k1)
		assert.Contains(t, err.Error(), "--trust-manifest-key "+k2)
	}
	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--trust-manifest-key", k1, "--trust-manifest-key", k2,
		"--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	out, err = runOut(t, NewRestoreCmd(), url, t.TempDir(), "--all", "--trust-manifest-key", k1, "--trust-manifest-key", k2,
		"--region", testRegion)
	require.NoError(t, err, out)

	// The next sync builds on it with K1 trusted, while the plaintext
	// version is in its chain.
	touchFile(t, src, "c.txt", "cargoship-test review3 c\n", time.Now().Add(-time.Hour))
	err = e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest")
	require.Error(t, err, "each run judges the chain again")
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--trust-manifest-key", k1))
	require.Len(t, encryptedVersions(t, e, prefix), 2)

	t.Run("the same key", func(t *testing.T) {
		const prefix = "plain-then-sealed-same-key"
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test review3 a\n"})
		require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
		touchFile(t, src, "b.txt", "cargoship-test review3 b\n", time.Now().Add(-time.Hour))
		require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1, "--encrypt-manifest"))
		require.Len(t, encryptedVersions(t, e, prefix), 1)
	})

	// #2363 review 4: the alias was resolved only over a chain with an
	// encrypted version, so the HEAD's data key, an ARN, never matched the
	// writer's alias, and the writer's own key was named as one that may
	// mean tampering.
	t.Run("the same key, named by an alias", func(t *testing.T) {
		ctx := context.Background()
		k, err := e.kms.CreateKey(ctx, &kms.CreateKeyInput{})
		require.NoError(t, err)
		alias := fmt.Sprintf("alias/cargoship-test-review4-%d", time.Now().UnixNano())
		_, err = e.kms.CreateAlias(ctx, &kms.CreateAliasInput{AliasName: aws.String(alias), TargetKeyId: k.KeyMetadata.KeyId})
		require.NoError(t, err)
		const prefix = "plain-then-sealed-alias"
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test review4 alias a\n"})
		require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", alias))
		e.storeUnderARN(t, prefix, alias, aws.ToString(k.KeyMetadata.Arn), map[string]bool{}) // as real S3 reports it
		touchFile(t, src, "b.txt", "cargoship-test review4 alias b\n", time.Now().Add(-time.Hour))
		require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", alias, "--encrypt-manifest"),
			"a sync that turns --encrypt-manifest on under its own key, named by an alias, needs nothing")
		require.Len(t, encryptedVersions(t, e, prefix), 1)
	})
}

// TestSync_AnAliasThatCantBeResolvedLeadsItsRefusal is the #2363 review's
// third round, last nit. A writer given an alias resolves it to judge the
// chain it builds on, and when KMS can't resolve it every encrypted version
// is refused, as nothing shows one is the writer's. The refusal led with the
// way past a key that isn't trusted, --trust-manifest-key, and gave why the
// alias failed after it; trusting a key isn't the remedy, so the failure
// leads.
func TestSync_AnAliasThatCantBeResolvedLeadsItsRefusal(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	k, err := e.kms.CreateKey(ctx, &kms.CreateKeyInput{})
	require.NoError(t, err)
	alias := fmt.Sprintf("alias/cargoship-test-review3-%d", time.Now().UnixNano())
	_, err = e.kms.CreateAlias(ctx, &kms.CreateAliasInput{AliasName: aws.String(alias), TargetKeyId: k.KeyMetadata.KeyId})
	require.NoError(t, err)
	const prefix = "alias-unresolved"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test review3 alias a\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", alias, "--encrypt-manifest"))
	e.storeUnderARN(t, prefix, alias, aws.ToString(k.KeyMetadata.Arn), map[string]bool{})

	_, err = e.kms.DeleteAlias(ctx, &kms.DeleteAliasInput{AliasName: aws.String(alias)})
	require.NoError(t, err)
	touchFile(t, src, "b.txt", "cargoship-test review3 alias b\n", time.Now().Add(-time.Hour))
	err = e.sync(t, src, prefix, "--kms-key-id", alias, "--encrypt-manifest")
	require.Error(t, err)
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	msg := err.Error()
	failure := strings.Index(msg, "couldn't be resolved")
	require.GreaterOrEqual(t, failure, 0, msg)
	assert.Less(t, failure, strings.Index(msg, "--trust-manifest-key"), "the resolution failure leads:\n%s", msg)
}
