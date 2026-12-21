//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rotatedDataset2638 syncs a.txt and b.txt under prefix with --kms-key-id
// k1, then c.txt too with --kms-key-id k2, a change of key, deletes tracked
// throughout. It returns the source tree and the dataset's ID.
func (e *uploadEmulator) rotatedDataset2638(t *testing.T, prefix, k1, k2 string) (src, dataset string) {
	t.Helper()
	src = writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2638 a\n", "b.txt": "cargoship-test 2638 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1, "--track-deletes"))
	touchFile(t, src, "c.txt", "cargoship-test 2638 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--track-deletes"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	return src, vs[0].DatasetID
}

// TestPrune_RefusesToCompactAChainAcrossAKeyChangeItWouldVouchForNoneOf pins
// the #2638 review's seventh point: prune stored a compaction under the key
// of the first data under a KMS key of the version it compacts, or else of
// an older version's (DataKey). A compaction of a version that stored no
// data, as a deletion-only sync writes one, is judged by a read as it reads
// each object it names under a KMS key: the version vouches for none of it.
// So over data under K1 and K2 it was stored under K2, prune exited 0, and
// verify --deep and restore of the dataset refused the data under K1. Prune
// refuses such a compaction now, exit 1, in a dry run too, with nothing
// changed, and names the way out.
func TestPrune_RefusesToCompactAChainAcrossAKeyChangeItWouldVouchForNoneOf(t *testing.T) {
	e := newUploadEmulator(t)
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "compaction-keys-2638"
	src, dataset := e.rotatedDataset2638(t, prefix, k1, k2)
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--track-deletes"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	require.Empty(t, vs[2].Files, "a deletion-only version")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[2].UploadID
	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, "the dataset reads with no flag before the prune:\n%s", out)
	before := e.keys(t, prefix)

	for _, dry := range []bool{true, false} {
		var args []string
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := e.prune2614(t, prefix, dataset, args...)
		t.Log(out)
		if err == nil && dry {
			t.Errorf("the dry run passed, exit 0:\n%s", out)
			continue
		}
		if err == nil {
			vout, verr := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			t.Fatalf("dry run %v: prune compacted a chain across a change of key it vouches for none of, exit 0:\n%s\n"+
				"verify --deep of the dataset after it: %v\n%s", dry, out, verr, vout)
		}
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.ErrorIs(t, err, manifest.ErrCompactionKeys)
		assert.ErrorContains(t, err, "refusing to prune dataset "+dataset+", so nothing was changed")
		assert.ErrorContains(t, err, k1)
		assert.ErrorContains(t, err, k2)
		assert.ErrorContains(t, err, "sync --force")
		assert.Equal(t, before, e.keys(t, prefix), "dry run %v: nothing written or deleted", dry)
	}
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, "and it reads as before:\n%s", out)
}

// TestPrune_CompactsAChainAcrossAKeyChangeWhoseVersionHoldsData pins what
// the refusal above leaves: a version that stored data of its own under the
// new key, as a sync after a change of key does, vouches for the data it
// names under the old one once compacted under the new, as a read judges it.
// So prune compacts it, and the dataset reads with no flag.
func TestPrune_CompactsAChainAcrossAKeyChangeWhoseVersionHoldsData(t *testing.T) {
	e := newUploadEmulator(t)
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "compaction-rotated-2638"
	_, dataset := e.rotatedDataset2638(t, prefix, k1, k2)
	vs := deletionTestVersions(t, e, prefix)

	out, err := e.prune2614(t, prefix, dataset)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload")
	assert.Equal(t, k2, e.manifestSSEKey(t, prefix, vs[1].UploadID), "under the key of the data it holds")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[1].UploadID
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	restoresAll(t, url, map[string]string{"a.txt": "cargoship-test 2638 a\n", "b.txt": "cargoship-test 2638 b\n",
		"c.txt": "cargoship-test 2638 c\n"})
}

// TestPrune_StoresTheBackupAsTheVersionWasStored pins the #2638 review's
// round 3: the .pre-compact.bak of a version, and the copy that records its
// compaction checked, were stored as the compaction is, under the KMS key
// its data was found under. A version whose manifest was stored outside KMS,
// which a read refuses and --trust-plaintext-manifest let prune compact, got
// a backup under that key, copied with the operator's credentials, which,
// put back in the manifest's place, read as genuine with no flag. Each is
// stored as the version's manifest was when prune read it.
func TestPrune_StoresTheBackupAsTheVersionWasStored(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	const prefix = "backup-as-stored-2638"
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	// v2's manifest stored again, as it is, under SSE-S3: as one planted.
	current := manifest.UploadKey(prefix, v2.UploadID, manifest.ManifestFileNameGZ)
	body := e.objectBody(t, current)
	_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(current),
		Body: bytes.NewReader(body), ServerSideEncryption: types.ServerSideEncryptionAes256})
	require.NoError(t, err)

	out, err := e.prune2614(t, prefix, v1.DatasetID, "--trust-plaintext-manifest")
	t.Log(out)
	require.NoError(t, err, out)
	head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(current + preCompactBackupSuffix)})
	require.NoError(t, err)
	assert.Equal(t, compactionChecked, head.Metadata[compactionMetaKey], "the copy that records the check")
	assert.Equal(t, types.ServerSideEncryptionAes256, head.ServerSideEncryption,
		"as the version was stored, not as the compaction is (under %s)", aws.ToString(head.SSEKMSKeyId))
	assert.Empty(t, aws.ToString(head.SSEKMSKeyId))
}

// TestPrune_UndoesACompactionAsTheVersionWasStored pins the #2638 review's
// eighth point: the undo of a compaction stored the version's manifest
// again as the compaction is stored, under the KMS key its data was found
// under. A version whose manifest was stored outside KMS, which a read
// refuses and --trust-plaintext-manifest let prune compact, read as genuine
// with no flag once undone. The undo stores it as it was stored, as the
// compaction found it.
func TestPrune_UndoesACompactionAsTheVersionWasStored(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	const prefix = "undo-as-stored-2638"
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	// v2's manifest stored again, as it is, under SSE-S3: as one planted.
	current := manifest.UploadKey(prefix, v2.UploadID, manifest.ManifestFileNameGZ)
	body := e.objectBody(t, current)
	_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(current),
		Body: bytes.NewReader(body), ServerSideEncryption: types.ServerSideEncryptionAes256})
	require.NoError(t, err)
	// Once the compaction has its backup, another command stores v1's
	// manifest again, so the compaction is undone.
	var hookErr error
	compactionHook(t, isBackupCopy, false, func(*http.Request) {
		m := e.manifestOf(t, prefix, v1.UploadID)
		m.SourcePath += "/cargoship-test-2638-stored-again"
		hookErr = m.UploadToS3(ctx, e.s3, true, manifest.StoredUnder(manifest.StoredSSE{
			Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: key}))
	})

	out, err := e.prune2614(t, prefix, v1.DatasetID, "--trust-plaintext-manifest")
	t.Log(out)
	require.NoError(t, hookErr)
	require.Error(t, err, out)
	require.ErrorContains(t, err, "so the compaction is undone")
	assert.Equal(t, v1.UploadID, e.manifestOf(t, prefix, v2.UploadID).PreviousManifestID, "the undo is stored")
	head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(current)})
	require.NoError(t, err)
	assert.Equal(t, types.ServerSideEncryptionAes256, head.ServerSideEncryption,
		"as the version was stored, not as the compaction is (under %s)", aws.ToString(head.SSEKMSKeyId))
	assert.Empty(t, aws.ToString(head.SSEKMSKeyId))
}

// TestPrune_CompactsByTheKeyOfWhatItNames pins the #2638 review, round 4,
// 1: a compaction that names no data of its own under a KMS key is judged
// by each object it names, and CompactionKey took the keys of each chain
// version's own sampled data instead. Those can be data a later version
// superseded, which the compaction doesn't name and prune deletes: v1's
// under K1, after v2 stored every file again under K2, and v3 deleted one.
// The prune was refused, exit 1, for a change of key the compaction names
// nothing of. It is compacted under K2 now, and the dataset reads.
func TestPrune_CompactsByTheKeyOfWhatItNames(t *testing.T) {
	e := newUploadEmulator(t)
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "compaction-named-2638"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2638 named a\n",
		"b.txt": "cargoship-test 2638 named b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1, "--track-deletes"))
	later := time.Now().Add(time.Minute)
	touchFile(t, src, "a.txt", "cargoship-test 2638 named a, again\n", later)
	touchFile(t, src, "b.txt", "cargoship-test 2638 named b, again\n", later)
	touchFile(t, src, "c.txt", "cargoship-test 2638 named c\n", later)
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--track-deletes"))
	require.NoError(t, os.Remove(filepath.Join(src, "c.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--track-deletes"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	require.Empty(t, vs[2].Files, "a deletion-only version")
	require.Len(t, vs[1].Files, 3, "a version that stored every file again")

	out, err := e.prune2614(t, prefix, vs[0].DatasetID)
	t.Log(out)
	require.NoError(t, err, "the compaction names nothing under K1:\n%s", out)
	require.Contains(t, out, "Compacted upload")
	assert.Equal(t, k2, e.manifestSSEKey(t, prefix, vs[2].UploadID), "under the key of the data it names")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[2].UploadID
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	restoresAll(t, url, map[string]string{"a.txt": "cargoship-test 2638 named a, again\n",
		"b.txt": "cargoship-test 2638 named b, again\n"})
}

// TestPrune_ATrustedCompactionIsStoredAsTheHeadWas pins the #2638 review,
// round 4, 2: a trust flag's effect is per run and never launders. A head a
// read refuses, stored outside KMS over data under the dataset's key, and
// compacted with --trust-plaintext-manifest, was stored under that key, as
// its data is: a possibly planted head, trusted by every read after, with
// no flag. The compaction is stored as the head was, and a read without the
// flag refuses it as before.
func TestPrune_ATrustedCompactionIsStoredAsTheHeadWas(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "compaction-trusted-2638"
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	head := e.plantTombstones2614(t, prefix, v1, v2)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + head.UploadID
	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.ErrorIs(t, err, manifest.ErrManifestDowngrade, "a read refuses the head:\n%s", out)

	out, err = e.prune2614(t, prefix, v2.DatasetID, "--trust-plaintext-manifest")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "trusted on request")
	require.Contains(t, out, "Compacted upload")
	assert.Empty(t, e.manifestSSEKey(t, prefix, head.UploadID), "stored as the head was, not under its data's key")
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, "a read without the flag refuses the compaction as it refused the head:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--trust-plaintext-manifest", "--region", testRegion)
	require.NoError(t, err, "and with the flag it reads:\n%s", out)
}
