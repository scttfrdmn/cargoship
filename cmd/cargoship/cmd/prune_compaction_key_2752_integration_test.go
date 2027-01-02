//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// plantKeyedHead2752 plants a version over head, as anyone who may
// PutObject can: an incremental naming one file of its own, x.txt, at its
// own root, stored under KMS key key, and a manifest recording that key,
// stored under it too, after its data. It returns the planted version.
func (e *uploadEmulator) plantKeyedHead2752(t *testing.T, prefix string, head *manifest.Manifest,
	key string) *manifest.Manifest {
	t.Helper()
	id, err := manifest.NewUploadID(time.Now())
	require.NoError(t, err)
	planted := *head
	planted.UploadID = id
	planted.PreviousManifestID = head.UploadID
	planted.VersionOrdinal = head.VersionOrdinal + 1
	planted.SyncType = manifest.SyncTypeIncremental
	planted.Chunks, planted.DeletedPaths = nil, nil
	planted.Shards = slices.Clone(head.Shards)
	for i := range planted.Shards {
		planted.Shards[i].Prefix = strings.Replace(planted.Shards[i].Prefix, head.UploadID, id, 1)
		planted.Shards[i].ChunkCount, planted.Shards[i].FileCount = 0, 0
		planted.Shards[i].UncompressedSize, planted.Shards[i].CompressedSize = 0, 0
		planted.Shards[i].ChunkKeys = nil
	}
	i := slices.IndexFunc(head.Files, func(f manifest.FileEntry) bool { return strings.Contains(f.S3Key, head.UploadID) })
	require.GreaterOrEqual(t, i, 0, "head stores a file of its own")
	const body = "cargoship-test 2752 x\n"
	f := head.Files[i]
	f.S3Key = strings.Replace(f.S3Key, head.UploadID, id, 1)
	f.Path, f.Size, f.ModTime = "x.txt", int64(len(body)), time.Now()
	f.Checksum, f.ContentHash = "", ""
	planted.Files = []manifest.FileEntry{f}
	planted.TotalFiles, planted.TotalBytes, planted.TotalChunks = 1, int64(len(body)), 0
	planted.Encryption = &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}
	planted.CreatedAt = time.Now()
	put := func(at string, b []byte) string {
		out, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(at), Body: bytes.NewReader(b), ServerSideEncryption: types.ServerSideEncryptionAwsKms,
			SSEKMSKeyId: aws.String(key)})
		require.NoError(t, err)
		return aws.ToString(out.ETag)
	}
	// #3170: with the ETag its PUT gave, as a direct upload records of each
	// file it stores, so the planted manifest reads as one this release wrote.
	planted.Files[0].ObjectETag = put(manifest.NewObjectKeys(&planted, prefix).Key(f.S3Key), []byte(body))
	m, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	put(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ), m)
	return &planted
}

// refusal2752 is the start of the refusal of a compaction of kept version
// head under KMS key key, the key of its own data, whose chain's base shows
// another key or none.
func refusal2752(head, key string) string {
	return "kept version " + head + " is compacted, and its compaction would be stored under KMS key " + key
}

// TestPrune_RefusesACompactionUnderAPlantedHeadsKey pins #2752: a version
// planted over a dataset under K, by someone with PutObject alone, with its
// own data and its manifest under a key of theirs the operator may use,
// had prune --keep-last 1 store the compaction, the dataset's one manifest
// of the versions it then deletes, and its backup, under that key, with the
// operator's credentials. Once the key's owner revoked the grant, neither
// could be read. #2748 covered only a planted head with no data under KMS.
// The compaction's key is now taken only where the chain's base, the
// version it is built from, shows it too, or the operator vouches for it
// (--kms-key-id, storage.kms_key_id, the bucket's default), or
// --trust-manifest-key names it. Otherwise prune refuses, exit 1, before it
// changes anything, in a dry run too.
func TestPrune_RefusesACompactionUnderAPlantedHeadsKey(t *testing.T) {
	for i, tc := range []struct {
		name  string
		vouch []string // prune's args that vouch for the planted key, %s for it; none refuses
	}{
		{name: "a key only its planter vouches for"},
		{name: "--kms-key-id names it", vouch: []string{"--kms-key-id", "%s"}},
		{name: "--trust-manifest-key names it", vouch: []string{"--trust-manifest-key", "%s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			key, theirs := e.newKey(t), e.newKey(t)
			prefix := fmt.Sprintf("planted-key-2752-%d", i)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2752 a\n", "b.txt": "cargoship-test 2752 b\n"})
			require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1)
			v1 := ms[0]
			planted := e.plantKeyedHead2752(t, prefix, v1, theirs)
			before := e.keys(t, prefix)

			if tc.vouch == nil {
				for _, dry := range []bool{true, false} {
					var args []string
					if dry {
						args = append(args, "--dry-run")
					}
					out, err := e.prune2614(t, prefix, v1.DatasetID, args...)
					t.Log(out)
					require.Error(t, err, "dry run %v:\n%s", dry, out)
					assert.Equal(t, ExitError, ExitCode(err), "dry run %v: %v", dry, err)
					assert.ErrorContains(t, err, refusal2752(planted.UploadID, theirs), "dry run %v", dry)
					assert.ErrorContains(t, err, "#2752", "dry run %v", dry)
					assert.ErrorContains(t, err, "version "+v1.UploadID+", the base of its chain, shows its data under "+
						"KMS key "+key, "dry run %v", dry)
					assert.ErrorContains(t, err, "pass --kms-key-id "+theirs+" or --trust-manifest-key "+theirs,
						"dry run %v", dry)
					assert.ErrorContains(t, err, "once a change of key", "dry run %v", dry)
					assert.Equal(t, before, e.keys(t, prefix), "dry run %v: nothing is stored, and nothing deleted", dry)
					assert.Equal(t, theirs, e.manifestSSEKey(t, prefix, planted.UploadID))
				}
				return
			}
			args := slices.Clone(tc.vouch)
			args[1] = fmt.Sprintf(args[1], theirs)
			out, err := e.prune2614(t, prefix, v1.DatasetID, args...)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Equal(t, []string{planted.UploadID}, versionsUnder(t, e, prefix))
			assert.Equal(t, theirs, e.manifestSSEKey(t, prefix, planted.UploadID),
				"vouched for, the compaction is stored under its data's key, as v0.54.0 stored it")
		})
	}
}

// TestPrune_ACompactionUnderTheBasesKeyNeedsNoFlag pins what #2752 leaves as
// it was: a dataset under one key throughout, its chain's base under it
// too, is compacted under it with no flag.
func TestPrune_ACompactionUnderTheBasesKeyNeedsNoFlag(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	const prefix = "base-key-2752"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2752 a\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	touchFile(t, src, "b.txt", "cargoship-test 2752 b\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	touchFile(t, src, "c.txt", "cargoship-test 2752 c\n", time.Now().Add(-2*time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 3)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	head := ms[2]
	out, err := e.prune2614(t, prefix, head.DatasetID)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Equal(t, []string{head.UploadID}, versionsUnder(t, e, prefix))
	assert.Equal(t, key, e.manifestSSEKey(t, prefix, head.UploadID))
	restoresAll(t, "s3://"+e.bucket+"/"+prefix, map[string]string{"a.txt": "cargoship-test 2752 a\n",
		"b.txt": "cargoship-test 2752 b\n", "c.txt": "cargoship-test 2752 c\n"}, "--dataset-id", head.DatasetID)
}

// TestPrune_ABaseWithNoDataOfItsOwnShowsWhatItNames pins the #2752 review,
// round 1: the base of a chain can name no data of its own, as a version an
// earlier prune compacted from a deletion-only sync names only its pruned
// ancestors' data. Taken as a base that shows no key, a dataset under K
// throughout would be refused: sync under K, a deletion-only sync, prune
// --keep-last 1, a sync under K again, and prune --keep-last 1. Such a base
// shows the keys of the data it names in its pruned ancestors' roots, as the
// read chain samples them for it (#2495) and DataKeys reports them, with no
// HEAD of prune's own; without that fallback this prune is refused.
func TestPrune_ABaseWithNoDataOfItsOwnShowsWhatItNames(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	const prefix = "base-names-2752"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2752 a\n", "b.txt": "cargoship-test 2752 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--track-deletes"))
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--track-deletes"))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	v1, v2 := ms[0], ms[1]
	require.Empty(t, v2.Files, "v2 is deletion-only")
	out, err := e.prune2614(t, prefix, v2.DatasetID)
	t.Log(out)
	require.NoError(t, err, out)
	ms = e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	for _, k := range manifest.OwnObjectKeys(ms[0], prefix) {
		require.Contains(t, k, "/uploads/"+v1.UploadID+"/", "compacted v2 names v1's data alone")
	}
	touchFile(t, src, "c.txt", "cargoship-test 2752 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--track-deletes"))
	ms = e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	v3 := ms[1]
	require.Equal(t, v2.UploadID, v3.PreviousManifestID, "v3 builds on compacted v2")

	out, err = e.prune2614(t, prefix, v3.DatasetID)
	t.Log(out)
	require.NoError(t, err, "a dataset under K throughout:\n%s", out)
	assert.Equal(t, []string{v3.UploadID}, versionsUnder(t, e, prefix))
	assert.Equal(t, key, e.manifestSSEKey(t, prefix, v3.UploadID), "the compaction is stored under K")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix, map[string]string{"a.txt": "cargoship-test 2752 a\n",
		"c.txt": "cargoship-test 2752 c\n"}, "--dataset-id", v3.DatasetID)
}
