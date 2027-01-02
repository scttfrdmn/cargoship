//go:build integration

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_TrustDoesNotRewriteDataUnderAKey pins the #2641 review, 9.
// judgeBalanceChain dropped the guard that judged the chain, so with
// --trust-plaintext-manifest a manifest of an upload under a KMS key, stored
// again outside KMS with its encryption left out, passed it, and balance
// refused it only by its content (#903), which records no encryption: its
// chunks were rewritten as the bucket stores objects by default, and those
// under the key deleted. The flag now takes the manifest as genuine for
// reading only: --execute refuses data the guard finds under a KMS key, exit
// 1, with nothing changed, and a dry run says it would. Round 4: --repair
// --execute, which writes no data, stores the manifest as it was stored
// (TestBalanceRepair_TrustStoresTheRepairAsTheManifestWasStored), so it
// isn't refused.
func TestBalance_TrustDoesNotRewriteDataUnderAKey(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "balance2641trust"
	m := e.keyedChunked2614(t, prefix, key, 12, 2048)
	planted := *m
	planted.Encryption = nil
	e.storeOutsideKMS2614(t, &planted)
	before := e.keys(t, prefix)
	stored := e.manifestBody(t, prefix, m.UploadID)
	underKey := func(t *testing.T) {
		t.Helper()
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is written or deleted")
		assert.Equal(t, stored, e.manifestBody(t, prefix, m.UploadID), "the manifest isn't stored again")
		for _, c := range m.Chunks {
			head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key))})
			require.NoError(t, err)
			assert.Equal(t, key, aws.ToString(head.SSEKMSKeyId), "chunk %s is still under the key", c.S3Key)
		}
	}

	for _, args := range [][]string{{"--execute", "--yes", "--threshold", "1.01"}} {
		out, err := e.balance(t, prefix, m.UploadID, nil, append(args, "--trust-plaintext-manifest")...)
		t.Log(out)
		require.Error(t, err, "%v: the flag doesn't let balance write on data under the key:\n%s", args, out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade, "%v", args)
		assert.Equal(t, 1, ExitCode(err), "%v", args)
		assert.ErrorContains(t, err, "as genuine for reading only", "%v", args)
		underKey(t)
	}
	for _, args := range [][]string{{"--dry-run", "--threshold", "1.01"}} {
		out, err := e.balance(t, prefix, m.UploadID, nil, append(args, "--trust-plaintext-manifest")...)
		t.Log(out)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Contains(t, out, "trusted on request", "%v: the read takes it as genuine", args)
		assert.Contains(t, out, "would be REFUSED", "%v", args)
		assert.Contains(t, out, "as genuine for reading only", "%v", args)
		underKey(t)
	}
}

// TestBalanceRepair_TrustStoresTheRepairAsTheManifestWasStored: what the
// #2641 review's refusal keeps, and round 4's principle. A plaintext
// manifest stored outside KMS that records the key its data is under, as a
// release before v0.44.0 stored every one, is repaired with
// --trust-plaintext-manifest. The repair was stored under that key, as its
// content records it: a manifest a read took as genuine only on request,
// stored as CargoShip stores a genuine one, which every read trusted after.
// It is stored as the manifest was, outside KMS, so a read without the flag
// refuses it as before.
func TestBalanceRepair_TrustStoresTheRepairAsTheManifestWasStored(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "repair2641trust"
	m := e.keyedChunked2614(t, prefix, key, 12, 2048)
	// One file in a chunk named as a balance names one, which --repair
	// checks, and marks the version checked, so it stores the manifest.
	moved := *m
	moved.Files = append([]manifest.FileEntry(nil), m.Files...)
	rebalanced := "uploads/" + m.UploadID + "/shard-1/chunk-rebalance-9.tar.zst"
	_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
		CopySource: aws.String(e.bucket + "/" + manifest.ResolveObjectKey(m.Prefix, m.Bucket, moved.Files[0].S3Key)),
		Key:        aws.String(prefix + "/" + rebalanced)})
	require.NoError(t, err)
	moved.Files[0].S3Key = rebalanced
	e.storeOutsideKMS2614(t, &moved)
	alg, _ := e.manifestSSE2614(t, prefix, m.UploadID)
	require.NotEqual(t, "aws:kms", alg, "the test needs a manifest stored outside KMS")
	planted := e.manifestBody(t, prefix, m.UploadID)

	out, err := e.balance(t, prefix, m.UploadID, nil, "--repair", "--execute", "--trust-plaintext-manifest")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "trusted on request")
	require.NotEqual(t, planted, e.manifestBody(t, prefix, m.UploadID), "the repair is stored")
	after, _ := e.manifestSSE2614(t, prefix, m.UploadID)
	assert.Equal(t, alg, after, "stored as the manifest was, not under the key its content records")
	out, err = e.balance(t, prefix, m.UploadID, nil, "--repair")
	t.Log(out)
	require.Error(t, err, out)
	assert.Contains(t, out, "would be REFUSED", "a read without the flag refuses it as before")
}

// TestBalance_NoFlagGetsPastAChainItCantRead pins the #2641 review, 10: a
// version the chain builds on that can't be read refuses the balance, as it
// refuses sync, whatever the flags, and the refusal says what to do, not
// that a flag balances it.
func TestBalance_NoFlagGetsPastAChainItCantRead(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance2641chain"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2641 a\n"})
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	touchFile(t, src, "b.txt", "cargoship-test 2641 b\n", time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	parent, child := vs[0], vs[1]
	if child.PreviousManifestID != parent.UploadID {
		parent, child = child, parent
	}
	require.Equal(t, parent.UploadID, child.PreviousManifestID)
	e.putObject(t, manifest.UploadKey(prefix, parent.UploadID, manifest.ManifestFileNameGZ), "not a manifest")

	for _, args := range [][]string{{"--dry-run"}, {"--repair"}, {"--dry-run", "--trust-plaintext-manifest"}} {
		out, err := e.balance(t, prefix, child.UploadID, nil, args...)
		t.Log(out)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Contains(t, out+err.Error(), "can't be read", "%v", args)
		assert.Contains(t, out+err.Error(), "No flag gets past this", "%v", args)
		assert.Contains(t, out+err.Error(), "sync --force", "%v", args)
	}
}
