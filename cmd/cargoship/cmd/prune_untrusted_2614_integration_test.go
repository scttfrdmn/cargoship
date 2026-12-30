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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keyedDataset2614 syncs a.txt and b.txt under prefix with --kms-key-id key,
// then c.txt too, and returns the two versions, oldest first. Their
// manifests are plaintext, stored under key, as sync stores them.
func (e *uploadEmulator) keyedDataset2614(t *testing.T, prefix, key string) (v1, v2 *manifest.Manifest) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2614 a\n", "b.txt": "cargoship-test 2614 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	touchFile(t, src, "c.txt", "cargoship-test 2614 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	return ms[0], ms[1]
}

// plantTombstones2614 stores, as anyone who may only PutObject in the bucket
// can, a manifest at a new upload ID that builds on head: no files and no
// chunks, the paths of v1 named by base tombstoned, deletes tracked, and
// head's encryption claimed. It is stored with no SSE requested, so not
// under head's KMS key. It returns the planted manifest.
func (e *uploadEmulator) plantTombstones2614(t *testing.T, prefix string, v1, head *manifest.Manifest,
	bases ...string) *manifest.Manifest {
	t.Helper()
	id, err := manifest.NewUploadID(time.Now())
	require.NoError(t, err)
	planted := *head
	planted.UploadID = id
	planted.PreviousManifestID = head.UploadID
	planted.VersionOrdinal = head.VersionOrdinal + 1
	planted.SyncType = manifest.SyncTypeIncremental
	planted.Files, planted.Chunks = nil, nil
	planted.TotalFiles, planted.TotalBytes, planted.TotalChunks = 0, 0, 0
	planted.Shards = slices.Clone(head.Shards)
	for i := range planted.Shards {
		planted.Shards[i].ChunkCount, planted.Shards[i].FileCount = 0, 0
		planted.Shards[i].UncompressedSize, planted.Shards[i].CompressedSize = 0, 0
		planted.Shards[i].ChunkKeys = nil
	}
	planted.DeletedPaths = nil
	for _, b := range bases {
		planted.DeletedPaths = append(planted.DeletedPaths, pathOf(t, v1, b))
	}
	on := true
	planted.TrackDeletes = &on
	planted.CreatedAt = time.Now()
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
	return &planted
}

// namedDataKeys2614 returns the keys of the data objects m names, read
// under prefix: its files' and chunks'.
func namedDataKeys2614(m *manifest.Manifest, prefix string) []string {
	at := manifest.NewObjectKeys(m, prefix)
	var keys []string
	for _, f := range m.Files {
		if f.S3Key != "" {
			keys = append(keys, at.Key(f.S3Key))
		}
	}
	for _, c := range m.Chunks {
		keys = append(keys, at.Key(c.S3Key))
	}
	return keys
}

// prune2614 runs `dataset prune --keep-last 1 --force` on the dataset under
// prefix, with args, and returns what it printed and its error.
func (e *uploadEmulator) prune2614(t *testing.T, prefix, datasetID string, args ...string) (string, error) {
	t.Helper()
	return runOut(t, NewDatasetCmd(), append([]string{"prune", "s3://" + e.bucket + "/" + prefix, "--dataset-id",
		datasetID, "--keep-last", "1", "--force", "--region", testRegion}, args...)...)
}

// manifestSSEKey returns the KMS key upload id's manifest object is stored
// under, "" when it isn't under one.
func (e *uploadEmulator) manifestSSEKey(t *testing.T, prefix, id string) string {
	t.Helper()
	head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	return aws.ToString(head.SSEKMSKeyId)
}

// TestPrune_RefusesAPlantedVersion pins #2614: dataset prune read and
// rewrote manifests without the trust guard every reader judges them by. A
// version planted with PutObject alone at the head of a dataset under a KMS
// key, tombstoning a.txt and b.txt, was kept, compacted, stored again under
// the dataset's key with the operator's credentials, and a.txt's and b.txt's
// data deleted for good; verify --deep then passed. Prune now judges each
// kept version's chain as sync does before it plans anything, and refuses
// it, exit 1, with nothing changed.
func TestPrune_RefusesAPlantedVersion(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	const prefix = "planted2614"
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	planted := e.plantTombstones2614(t, prefix, v1, v2, "a.txt", "b.txt")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + planted.UploadID

	// What every reader makes of it.
	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, out)
	require.ErrorIs(t, err, manifest.ErrManifestDowngrade, out)

	before := e.keys(t, prefix)
	for _, dry := range []bool{true, false} {
		args := []string{}
		if dry {
			args = append(args, "--dry-run")
		}
		out, err = e.prune2614(t, prefix, v2.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "prune must refuse the planted version (dry run %v):\n%s", dry, out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.Contains(t, err.Error(), planted.UploadID)
		assert.NotContains(t, out, "Pruned")
		assert.NotContains(t, out, "Compacted")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is deleted or written (dry run %v)", dry)
	}
	for _, k := range namedDataKeys2614(v1, prefix) {
		assert.Contains(t, before, k, "v1's data is still stored")
	}
	assert.Empty(t, e.manifestSSEKey(t, prefix, planted.UploadID), "the plant isn't stored again under the dataset's key")
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, out)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade, "verify --deep still refuses it")

	t.Run("--trust-plaintext-manifest prunes it, as the operator says it is genuine", func(t *testing.T) {
		out, err := e.prune2614(t, prefix, v2.DatasetID, "--dry-run", "--trust-plaintext-manifest")
		t.Log(out)
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request")
		assert.Contains(t, out, "Dry run")
		assert.ElementsMatch(t, before, e.keys(t, prefix))
	})
}

// TestPrune_StillPrunesAGenuineKeyedDataset pins what #2614 must keep: a
// genuine dataset under a KMS key prunes, and its compaction is stored under
// the key its data is stored under.
func TestPrune_StillPrunesAGenuineKeyedDataset(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "genuine2614"
	_, v2 := e.keyedDataset2614(t, prefix, key)
	out, err := e.prune2614(t, prefix, v2.DatasetID)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	assert.Equal(t, key, e.manifestSSEKey(t, prefix, v2.UploadID))
	out, err = runOut(t, NewVerifyCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v2.UploadID, "--deep",
		"--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
}

// TestPrune_CompactionIsStoredUnderItsDataKey pins #2614's last part: the
// compaction was stored under the KMS key the kept version's manifest
// content records (applyManifestSSE), whatever it records. A version whose
// manifest is stored under the dataset's key, as its data is, so every reader
// trusts it, but whose content records another key, had its compaction
// stored under that other key, and verify --deep refused the dataset after.
// It is stored under the key the guard found its data under.
func TestPrune_CompactionIsStoredUnderItsDataKey(t *testing.T) {
	e := newUploadEmulator(t)
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "claimed2614"
	_, v2 := e.keyedDataset2614(t, prefix, key)
	// v2's manifest, recording another key, stored under the dataset's.
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v2.UploadID)
	require.NoError(t, err)
	require.NotNil(t, m.Encryption)
	m.Encryption.DataKMSKeyID = other
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key:  aws.String(manifest.UploadKey(prefix, v2.UploadID, manifest.ManifestFileNameGZ)),
		Body: bytes.NewReader(body), ServerSideEncryption: "aws:kms", SSEKMSKeyId: aws.String(key)})
	require.NoError(t, err)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID
	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, "a reader trusts it before the prune:\n%s", out)

	out, err = e.prune2614(t, prefix, v2.DatasetID)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Equal(t, key, e.manifestSSEKey(t, prefix, v2.UploadID), "stored under its data's key, not the one recorded")
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	assert.False(t, strings.Contains(out, "not trusted"), out)
}

// TestCompactVersion_JudgesTheChainAsRead pins #2614's compaction part:
// compactVersion reads the version and the versions it builds on again,
// with no guard, and stored their merge under the key the version's content
// records. Called with nothing listed to compare (listed nil), it compacted
// a planted version and stored it under the dataset's key. It judges the
// chain as it read it before it stores anything.
func TestCompactVersion_JudgesTheChainAsRead(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "compact2614"
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	planted := e.plantTombstones2614(t, prefix, v1, v2, "a.txt")
	before := e.keys(t, prefix)

	var warn bytes.Buffer
	compacted, err := compactVersion(context.Background(), &warn, e.s3, e.bucket, prefix, planted.UploadID,
		v2.DatasetID, time.Time{}, nil, nil, newPruneTrust(e.s3, nil, e.bucket, prefix, false, nil))
	t.Log(warn.String())
	require.Error(t, err)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.False(t, compacted)
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is stored: no compaction, and no backup")
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, planted.UploadID)
	require.NoError(t, err)
	assert.Equal(t, v2.UploadID, m.PreviousManifestID, "the plant isn't compacted")
	assert.Empty(t, e.manifestSSEKey(t, prefix, planted.UploadID))
}
